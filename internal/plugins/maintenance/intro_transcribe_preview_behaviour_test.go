// file: internal/plugins/maintenance/intro_transcribe_preview_behaviour_test.go
// guid: f479366b-0525-4f2f-a944-65aa99b39977

package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/serverdecode"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/previewtest"
)

// liveTranscribeParams adds dry_run=false to a params object (empty means {}):
// the op previews unless a run states otherwise, and the tests that drive the
// transcribe run itself want the run.
func liveTranscribeParams(params string) json.RawMessage {
	m := map[string]any{}
	if params != "" {
		if err := json.Unmarshal([]byte(params), &m); err != nil {
			panic(err)
		}
	}
	m["dry_run"] = false
	b, err := json.Marshal(m)
	if err != nil {
		panic(err)
	}
	return b
}

// lastProgressReporter keeps the last progress message, which is where the op
// puts its summary.
type lastProgressReporter struct {
	fakeReporter
	pmu  sync.Mutex
	last string
}

func (r *lastProgressReporter) UpdateProgress(_, _ int, msg string) error {
	r.pmu.Lock()
	defer r.pmu.Unlock()
	r.last = msg
	return nil
}

func (r *lastProgressReporter) lastMessage() string {
	r.pmu.Lock()
	defer r.pmu.Unlock()
	return r.last
}

// transcribeWriteStore is a MockStore that counts the writes the transcribe op
// makes: book rows (UpdateBook, which ModifyBook's mock fallback ends in) and
// the stats:transcribe key (PutTranscribeStats).
type transcribeWriteStore struct {
	*database.MockStore
	bookWrites  atomic.Int64
	statsWrites atomic.Int64
}

func (s *transcribeWriteStore) PutTranscribeStats(*database.TranscribeStats) error {
	s.statsWrites.Add(1)
	return nil
}

func (s *transcribeWriteStore) GetTranscribeStats() (*database.TranscribeStats, error) {
	return nil, nil
}

func newTranscribeWriteStore(books map[string]*database.Book) *transcribeWriteStore {
	ts := &transcribeWriteStore{}
	ts.MockStore = &database.MockStore{
		ListBookIDsFunc: func() ([]string, error) {
			ids := make([]string, 0, len(books))
			for id := range books {
				ids = append(ids, id)
			}
			return ids, nil
		},
		GetBookByIDFunc: func(id string) (*database.Book, error) {
			if b, ok := books[id]; ok {
				c := *b
				return &c, nil
			}
			return nil, nil
		},
		GetBookFilesFunc: func(string) ([]database.BookFile, error) { return nil, nil },
		UpdateBookFunc: func(_ string, b *database.Book) (*database.Book, error) {
			ts.bookWrites.Add(1)
			return b, nil
		},
	}
	return ts
}

// TestPreviewBehaviour_TranscribeBookIntros runs the registered op with the
// params the /api/v3/ops start path would queue for each mode, for the full
// transcribe path and for extract_only. The book's source file is absent, so a
// live run reaches its first writes (clip cache directory, book status row,
// stats:transcribe) without ffmpeg or Whisper. A preview must make none of
// them, must not be refused by the server-decode switch, and must say what it
// would do; a live run must write.
func TestPreviewBehaviour_TranscribeBookIntros(t *testing.T) {
	origCache := config.Get().WhisperClipCacheDir
	config.SetForTest(func(c *config.Config) { c.WhisperClipCacheDir = "" })
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { c.WhisperClipCacheDir = origCache }) })

	for _, extra := range []string{``, `,"extract_only":true`} {
		for _, tc := range []struct {
			mode      string
			wantWrite bool
		}{
			{"preview", false},
			{"live", true},
		} {
			t.Run(tc.mode+extra, func(t *testing.T) {
				root := t.TempDir()
				store := newTranscribeWriteStore(map[string]*database.Book{
					"book-1": {ID: "book-1", Title: "Example Book", FilePath: filepath.Join(root, "missing", "example.mp3")},
					"book-2": {ID: "book-2", Title: "Another Book", FilePath: filepath.Join(root, "missing", "another.mp3")},
				})
				p := New(fakeDeps{store: store, root: root})
				def := p.introTranscribeDef()

				// Decoding is off: only a live run may be refused for it.
				t.Setenv(serverdecode.EnvVar, "")
				if tc.wantWrite {
					t.Setenv(serverdecode.EnvVar, "1")
				}

				params, err := previewtest.Resolve(def.Preview, json.RawMessage("{"+strings.TrimPrefix(extra, ",")+"}"), tc.mode)
				if err != nil {
					t.Fatalf("Resolve(%s): %v", tc.mode, err)
				}
				rep := &lastProgressReporter{}
				if err := def.Run(context.Background(), params, rep); err != nil {
					t.Fatalf("Run(%s) with %s: %v", tc.mode, params, err)
				}

				cacheDir := wavCacheDir(root)
				_, statErr := os.Stat(cacheDir)
				cacheMade := statErr == nil
				if !tc.wantWrite {
					if n := store.bookWrites.Load(); n != 0 {
						t.Fatalf("preview wrote %d book rows", n)
					}
					if n := store.statsWrites.Load(); n != 0 {
						t.Fatalf("preview wrote the stats:transcribe key %d times", n)
					}
					if cacheMade {
						t.Fatalf("preview created the clip cache directory %s", cacheDir)
					}
					// The exact prefix: scripts/transcribe_monitor.py's PREVIEW_MARKER
					// matches it to detect a relaunch that came back as a preview.
					if last := rep.lastMessage(); !strings.HasPrefix(last, "PREVIEW (dry_run") || !strings.Contains(last, "would") || !strings.Contains(last, " 2 books") {
						t.Fatalf("preview did not report its selection: %q", last)
					}
					return
				}
				if store.bookWrites.Load() < 1 {
					t.Fatalf("live run wrote no book rows (params %s)", params)
				}
				if store.statsWrites.Load() < 1 {
					t.Fatalf("live run never wrote the stats:transcribe key (params %s)", params)
				}
				if !cacheMade {
					t.Fatalf("live run never created the clip cache directory %s", cacheDir)
				}
			})
		}
	}
}

// allProgressReporter keeps every progress message, in order.
type allProgressReporter struct {
	fakeReporter
	pmu  sync.Mutex
	msgs []string
}

func (r *allProgressReporter) UpdateProgress(_, _ int, msg string) error {
	r.pmu.Lock()
	defer r.pmu.Unlock()
	r.msgs = append(r.msgs, msg)
	return nil
}

// TestIntroTranscribe_ProgressNamesTheMode: every progress message of a run
// opens with its mode, in every path (full transcribe, extract_only and
// reparse_only), including the "Selecting work" line both modes report
// before they diverge, so a reader of whichever message is
// current (scripts/transcribe_monitor.py) can tell a preview from a live run.
// The exact prefixes are the monitor's PREVIEW_MARKER and LIVE_MARKER.
func TestIntroTranscribe_ProgressNamesTheMode(t *testing.T) {
	if introPreviewMarker != "PREVIEW (dry_run, nothing written) — " || introLiveMarker != "LIVE — " {
		t.Fatalf("markers changed (%q, %q): change scripts/transcribe_monitor.py's PREVIEW_MARKER and LIVE_MARKER with them",
			introPreviewMarker, introLiveMarker)
	}
	origCache := config.Get().WhisperClipCacheDir
	config.SetForTest(func(c *config.Config) { c.WhisperClipCacheDir = "" })
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { c.WhisperClipCacheDir = origCache }) })

	const preview, live = "PREVIEW (dry_run, nothing written) — ", "LIVE — "
	for _, tc := range []struct {
		body, marker, first string
	}{
		{`{}`, preview, "Selecting work"},
		{`{"dry_run":false}`, live, "Selecting work"},
		{`{"extract_only":true}`, preview, "Selecting work"},
		{`{"extract_only":true,"dry_run":false}`, live, "Selecting work"},
		{`{"reparse_only":true}`, preview, "Reparsing intros"},
		{`{"reparse_only":true,"dry_run":false}`, live, "Reparsing intros"},
	} {
		t.Run(tc.body, func(t *testing.T) {
			root := t.TempDir()
			store := newTranscribeWriteStore(map[string]*database.Book{
				"book-1": {ID: "book-1", Title: "Example Book", FilePath: filepath.Join(root, "missing", "example.mp3")},
			})
			p := New(fakeDeps{store: store, root: root})
			t.Setenv(serverdecode.EnvVar, "1")
			rep := &allProgressReporter{}
			if err := p.runIntroTranscribe(context.Background(), json.RawMessage(tc.body), rep); err != nil {
				t.Fatalf("%s: %v", tc.body, err)
			}
			rep.pmu.Lock()
			defer rep.pmu.Unlock()
			if len(rep.msgs) < 2 {
				t.Fatalf("%s: want the first progress line and at least one more, got %q", tc.body, rep.msgs)
			}
			if !strings.Contains(rep.msgs[0], tc.first) {
				t.Fatalf("%s: first message %q is not the %q line", tc.body, rep.msgs[0], tc.first)
			}
			for _, m := range rep.msgs {
				if !strings.HasPrefix(m, tc.marker) {
					t.Errorf("%s: progress message %q does not open with %q", tc.body, m, tc.marker)
				}
			}
		})
	}
}

// A preview is not refused when decoding is off, and a live run still is: the
// switch guards the ffmpeg path, which a preview never takes.
func TestIntroTranscribe_PreviewSkipsServerDecodeCheck(t *testing.T) {
	t.Setenv(serverdecode.EnvVar, "")
	store := newTranscribeWriteStore(map[string]*database.Book{"book-1": {ID: "book-1"}})
	p := New(fakeDeps{store: store, root: t.TempDir()})
	if err := p.runIntroTranscribe(context.Background(), json.RawMessage(`{}`), &fakeReporter{}); err != nil {
		t.Fatalf("a preview must not be refused by the decode switch: %v", err)
	}
	err := p.runIntroTranscribe(context.Background(), json.RawMessage(`{"dry_run":false}`), &fakeReporter{})
	if !errors.Is(err, serverdecode.ErrRefused) {
		t.Fatalf("a live run must still be refused with decoding off, got %v", err)
	}
}

// The checkpoint a run writes must not carry dry_run or dryRun: ResumeRestart merges the
// checkpoint OVER the run's original params, so a dry_run key in it would
// override the live run's dry_run=false on resume. Left out (nil, omitempty),
// the original dry_run=false survives and a resumed live run stays live.
func TestIntroTranscribe_CheckpointLeavesDryRunAlone(t *testing.T) {
	only := true
	raw, err := json.Marshal(introTranscribeParams{LastBookID: "book-1", OnlyMissing: &only})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"dry_run", "dryRun"} {
		if _, has := m[k]; has {
			t.Fatalf("checkpoint carries %s and would override the resumed run's mode: %s", k, raw)
		}
	}
}

// TestIntroTranscribe_ResolvesBothSpellings: the op reads dryRun as well as
// dry_run, as the rest of the op family does, so {"dryRun":false} runs for
// real instead of being ignored into a preview, and a body that sends both
// with different values is refused. The declared Preview carries both keys,
// so /api/v3/ops writes both when it resolves a mode.
func TestIntroTranscribe_ResolvesBothSpellings(t *testing.T) {
	origCache := config.Get().WhisperClipCacheDir
	config.SetForTest(func(c *config.Config) { c.WhisperClipCacheDir = "" })
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { c.WhisperClipCacheDir = origCache }) })

	keys := (&Plugin{}).introTranscribeDef().Preview.ModeKeys()
	if strings.Join(keys, ",") != "dry_run,dryRun" {
		t.Fatalf("Preview mode keys = %v, want [dry_run dryRun]", keys)
	}
	for _, tc := range []struct {
		body      string
		wantWrite bool
		wantErr   bool
	}{
		{`{"dryRun":false}`, true, false},
		{`{"dryRun":true}`, false, false},
		{`{"dry_run":false,"dryRun":false}`, true, false},
		{`{"dry_run":false,"dryRun":true}`, false, true},
	} {
		t.Run(tc.body, func(t *testing.T) {
			root := t.TempDir()
			store := newTranscribeWriteStore(map[string]*database.Book{
				"book-1": {ID: "book-1", Title: "Example Book", FilePath: filepath.Join(root, "missing", "example.mp3")},
			})
			p := New(fakeDeps{store: store, root: root})
			t.Setenv(serverdecode.EnvVar, "1")
			err := p.runIntroTranscribe(context.Background(), json.RawMessage(tc.body), &lastProgressReporter{})
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "disagree") {
					t.Fatalf("%s: want a disagreement error, got %v", tc.body, err)
				}
			} else if err != nil {
				t.Fatalf("%s: %v", tc.body, err)
			}
			if got := store.bookWrites.Load() > 0; got != tc.wantWrite {
				t.Fatalf("%s: wrote book rows = %v, want %v", tc.body, got, tc.wantWrite)
			}
		})
	}
}
