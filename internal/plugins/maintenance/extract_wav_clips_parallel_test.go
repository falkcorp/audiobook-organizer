// file: internal/plugins/maintenance/extract_wav_clips_parallel_test.go
// guid: 6f0d8f4e-2b7a-4c19-9f53-8a1c4d7e2b96

package maintenance

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// wavRun is a library of n one-file books and a core env over it.
type wavRun struct {
	p     *Plugin
	env   extractWAVClipsEnv
	ids   []string // in ListBookIDs order
	cache string
	logs  *wavLogs
}

// wavLogs records the book_id of each "extracted" line, in order.
type wavLogs struct {
	slog.Handler
	mu        sync.Mutex
	extracted []string
}

func (h *wavLogs) Handle(_ context.Context, r slog.Record) error {
	if r.Message != "extract-wav-clips: extracted" {
		return nil
	}
	r.Attrs(func(a slog.Attr) bool {
		if a.Key != "book_id" {
			return true
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		h.extracted = append(h.extracted, a.Value.String())
		return false
	})
	return nil
}

func newWAVRun(t *testing.T, n int, ffmpeg string) *wavRun {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "ffmpeg"), []byte("#!/bin/sh\n"+ffmpeg), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	s := t6g4MemStore(t)
	root := t.TempDir()
	for i := range n {
		src := filepath.Join(root, fmt.Sprintf("book-%02d", i), "01.m4b")
		if err := os.MkdirAll(filepath.Dir(src), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(src, fmt.Appendf(nil, "source-%02d", i), 0o644); err != nil {
			t.Fatal(err)
		}
		b, err := s.CreateBook(&database.Book{Title: fmt.Sprintf("Book %02d", i), FilePath: filepath.Dir(src)})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.CreateBookFile(&database.BookFile{BookID: b.ID, FilePath: src}); err != nil {
			t.Fatal(err)
		}
	}
	ids, err := s.ListBookIDs()
	if err != nil {
		t.Fatal(err)
	}
	p := &Plugin{deps: rootDirDeps{fakeDeps: fakeDeps{store: s}, root: root}}
	logs := &wavLogs{Handler: slog.NewTextHandler(io.Discard, nil)}
	base := t6g4HeadBase(&fakeReporter{}, true, headT6G4Store{OpsStore: s, deps: p.deps}, headT6G4Writer{store: s})
	base.Logger = func() *slog.Logger { return slog.New(logs) }
	return &wavRun{p: p, env: extractWAVClipsEnv{t6g4Base: base}, ids: ids, cache: wavCacheDir(root), logs: logs}
}

func (r *wavRun) run(ctx context.Context) (extractWAVResult, error) {
	return r.p.runExtractWAVClipsCore(ctx, extractWAVParams{}, r.env)
}

func (r *wavRun) cacheNames(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(r.cache)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// wavShimOK writes a clip to ffmpeg's last argument.
const wavShimOK = `for a; do last="$a"; done
printf 'RIFFclip' > "$last"
`

// The books of a page are cut and hashed side by side, never more than
// extractWAVWorkers at once. The hash used to run under the tally mutex, which
// made the pool serial.
func TestExtractWAVClips_HashesBesideEachOtherWithinTheBound(t *testing.T) {
	r := newWAVRun(t, 3*extractWAVWorkers, wavShimOK)

	var mu sync.Mutex
	inside, peak := 0, 0
	both := make(chan struct{})
	release := sync.OnceFunc(func() { close(both) })
	orig := hashWAVClipFn
	t.Cleanup(func() { hashWAVClipFn = orig })
	hashWAVClipFn = func(path string) (string, error) {
		mu.Lock()
		inside++
		peak = max(peak, inside)
		if inside == 2 {
			release()
		}
		mu.Unlock()
		defer func() {
			mu.Lock()
			inside--
			mu.Unlock()
		}()
		select {
		case <-both:
		case <-time.After(10 * time.Second):
			t.Error("no second worker entered the hash while the first was in it")
			release() // fail once, not once per book
		}
		return orig(path)
	}

	res, err := r.run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Extracted != len(r.ids) || res.Failed != 0 || res.HashFailed != 0 {
		t.Fatalf("result %+v, want %d extracted", res, len(r.ids))
	}
	if peak < 2 || peak > extractWAVWorkers {
		t.Fatalf("peak workers in the hash = %d, want 2..%d", peak, extractWAVWorkers)
	}
}

// The per-book lines come out in the run's book order, whatever order the
// workers finish in.
func TestExtractWAVClips_LogsInBookOrder(t *testing.T) {
	// The first books sleep longest, so they finish last.
	r := newWAVRun(t, extractWAVWorkers, `for a; do last="$a"; done
case "$3" in
*book-00*) sleep 0.4 ;;
*book-01*) sleep 0.3 ;;
*book-02*) sleep 0.2 ;;
esac
printf 'RIFFclip' > "$last"
`)
	if _, err := r.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(r.logs.extracted, r.ids) {
		t.Fatalf("extracted lines for %v, want book order %v", r.logs.extracted, r.ids)
	}
}

// A failed ffmpeg leaves nothing in the cache: a half-written clip at the final
// name would be taken as cached by every later run.
func TestExtractWAVClips_FailedCutLeavesNoFile(t *testing.T) {
	r := newWAVRun(t, 3, `for a; do last="$a"; done
printf 'RIFFpart' > "$last"
exit 1
`)
	res, err := r.run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Failed != 3 || res.Extracted != 0 {
		t.Fatalf("result %+v, want 3 failed", res)
	}
	if names := r.cacheNames(t); len(names) != 0 {
		t.Fatalf("cache holds %v after failed cuts, want nothing", names)
	}
}

// Cancel kills the running ffmpeg processes, starts no more, returns the
// context's error, counts nothing as failed and leaves no file.
func TestExtractWAVClips_CancelStopsAndCleansUp(t *testing.T) {
	marks := t.TempDir()
	// exec, so the kill reaches the sleeper and closes the output pipe.
	r := newWAVRun(t, 3*extractWAVWorkers, `for a; do last="$a"; done
printf 'RIFFpart' > "$last"
mktemp "`+marks+`/started.XXXXXX" >/dev/null
exec sleep 60
`)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	type outcome struct {
		res extractWAVResult
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := r.run(ctx)
		done <- outcome{res, err}
	}()

	started := func() int {
		entries, _ := os.ReadDir(marks)
		return len(entries)
	}
	deadline := time.Now().Add(20 * time.Second)
	for started() < extractWAVWorkers {
		if time.Now().After(deadline) {
			t.Fatalf("only %d ffmpeg processes started, want %d", started(), extractWAVWorkers)
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()

	select {
	case got := <-done:
		if !errors.Is(got.err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", got.err)
		}
		if got.res.Failed != 0 || got.res.Extracted != 0 {
			t.Fatalf("result %+v, want nothing extracted or failed", got.res)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("run did not return after cancel")
	}
	if n := started(); n != extractWAVWorkers {
		t.Fatalf("%d ffmpeg processes started, want %d", n, extractWAVWorkers)
	}
	if names := r.cacheNames(t); len(names) != 0 {
		t.Fatalf("cache holds %v after cancel, want nothing", names)
	}
}

// A cancel that stops the hash write-back leaves no clip: with skip_existing, a
// cached clip would stop every later run from writing the hash.
func TestExtractWAVClips_CancelBeforeWriteBackLeavesBookToRedo(t *testing.T) {
	r := newWAVRun(t, 1, wavShimOK)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Hold the book, so the write-back has to wait and sees the cancel.
	held, err := booklock.Hold(context.Background(), r.ids[0])
	if err != nil {
		t.Fatal(err)
	}
	release := sync.OnceFunc(held)
	t.Cleanup(release)
	orig := hashWAVClipFn
	t.Cleanup(func() { hashWAVClipFn = orig })
	hashWAVClipFn = func(path string) (string, error) {
		cancel()
		return orig(path)
	}

	res, err := r.run(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if res.HashFailed != 0 || res.Extracted != 0 {
		t.Fatalf("result %+v, want the interrupted book tallied nowhere", res)
	}
	if names := r.cacheNames(t); len(names) != 0 {
		t.Fatalf("cache holds %v, want nothing for the next run to skip", names)
	}

	release()
	hashWAVClipFn = orig
	res, err = r.run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Extracted != 1 || res.Skipped != 0 || res.HashFailed != 0 {
		t.Fatalf("next run %+v, want the book redone", res)
	}
}
