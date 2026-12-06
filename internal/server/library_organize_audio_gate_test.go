// file: internal/server/library_organize_audio_gate_test.go
// version: 1.0.0
// guid: 4e9b7a12-c05d-4f83-b6a1-2d8f90e3c714
// last-edited: 2026-12-03

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	audiobookspkg "github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/organizer"
	"github.com/falkcorp/audiobook-organizer/internal/testutil"
)

// organizeEnforcesAudioGate is the whole policy: a run that names no books
// (the scheduled library_organize task, "organize library", a folder scope) is
// automatic and bulk and is gated; a run that names its books is a pick that
// stands, unless its enqueuer asks for the gate (import's auto_organize).
func TestLibraryOrganizeEnforcesTheAudioGateOnAutomaticAndBulkRunsOnly(t *testing.T) {
	folder := "/downloads/incoming"
	cases := []struct {
		name string
		p    libraryOrganizeParams
		want bool
	}{
		{"scheduled task: no params at all", libraryOrganizeParams{}, true},
		{"whole library, metadata first", libraryOrganizeParams{FetchMetadataFirst: true}, true},
		{"folder scope", libraryOrganizeParams{FolderPath: &folder}, true},
		{"explicit empty list is still not a pick of books", libraryOrganizeParams{BookIDs: []string{}}, true},
		{"a person's pick of specific books", libraryOrganizeParams{BookIDs: []string{"b1", "b2"}}, false},
		{"import auto_organize for one book", libraryOrganizeParams{BookIDs: []string{"b1"}, RequireReadableAudio: true}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, organizeEnforcesAudioGate(tc.p))
		})
	}
}

// recordingOrganizeWriter captures the Request library.organize hands the
// organize service.
type recordingOrganizeWriter struct{ got *OrganizeRequest }

func (w *recordingOrganizeWriter) PerformOrganize(_ context.Context, req *OrganizeRequest, _ logger.Logger) (*organizer.Stats, error) {
	w.got = req
	return nil, nil
}

// The decision reaches the Request the service sees, on both the HEAD shell
// and the native kind (they share libraryOrganizeCore).
func TestLibraryOrganizeCorePassesTheAudioGateDecisionToTheService(t *testing.T) {
	env := func(w libraryOrganizeWriter) libraryOrganizeEnv {
		return libraryOrganizeEnv{t7Env: t7Env{Log: func(slog.Level, string, ...slog.Attr) {}}, Writer: w}
	}
	for _, tc := range []struct {
		name string
		p    libraryOrganizeParams
		want bool
	}{
		{"nightly", libraryOrganizeParams{}, true},
		{"explicit pick", libraryOrganizeParams{BookIDs: []string{"b1"}}, false},
		{"import auto_organize", libraryOrganizeParams{BookIDs: []string{"b1"}, RequireReadableAudio: true}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &recordingOrganizeWriter{}
			_, err := libraryOrganizeCore(context.Background(), tc.p, env(w))
			require.NoError(t, err)
			require.NotNil(t, w.got)
			require.Equal(t, tc.want, w.got.RequireReadableAudio)
		})
	}
}

// End to end through the real organize service. A book the post-scan hook held
// back (its row is at the attempt ceiling for a reason that is not a timeout:
// a settled fault) was organized and version-linked anyway by the nightly
// library.organize, which did not ask for the gate. The twin with a measured
// duration is organized by every run, so a held book cannot be mistaken for a
// pipeline that did nothing.
func TestLibraryOrganizeHoldsBackSettledAudioFaultsUnlessAPersonPickedTheBook(t *testing.T) {
	if testing.Short() {
		t.Skip("touches the filesystem and the full organize pipeline")
	}
	store := autoOrganizeTestStore(t)
	src, root := t.TempDir(), t.TempDir()
	author, err := store.CreateAuthor("Some Author")
	require.NoError(t, err)

	mk := func(title string, settledFault bool) *database.Book {
		p := filepath.Join(src, title+".mp3")
		require.NoError(t, os.WriteFile(p, []byte("audio-bytes-"+title), 0o644))
		b, cerr := store.CreateBook(&database.Book{FilePath: p, Title: title, AuthorID: &author.ID})
		require.NoError(t, cerr)
		f := &database.BookFile{BookID: b.ID, FilePath: p, TrackNumber: 1, Format: "mp3"}
		if settledFault {
			for range database.DeepScanMaxAttempts {
				f.RecordDurationProbeFailure("probe returned 0s")
			}
		} else {
			require.NoError(t, f.SetMeasuredDuration(3600))
		}
		require.NoError(t, store.CreateBookFile(f))
		return b
	}
	good := mk("Batman Year One", false)
	nightlyHeld := mk("Hush", true)
	pickedHeld := mk("Knightfall", true)
	importHeld := mk("Zero Year", true)

	oldCfg := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(oldCfg) })
	config.SetForTest(func(c *config.Config) {
		c.RootDir = root
		c.OrganizationStrategy = "copy"
	})
	srv := &Server{store: store, organizeService: audiobookspkg.NewOrganizeService(store)}
	env := libraryOrganizeEnv{t7Env: t7Env{Log: func(slog.Level, string, ...slog.Attr) {}}, Writer: headLibraryOrganize{s: srv}}
	run := func(p libraryOrganizeParams) map[string]any {
		t.Helper()
		result, err := libraryOrganizeCore(context.Background(), p, env)
		require.NoError(t, err)
		return result
	}
	touched := func(orig *database.Book) bool {
		t.Helper()
		got, gerr := store.GetBookByID(orig.ID)
		require.NoError(t, gerr)
		require.NotNil(t, got)
		return got.FilePath != orig.FilePath || got.VersionGroupID != nil ||
			(got.LibraryState != nil && *got.LibraryState != "" && *got.LibraryState != "imported")
	}

	// The scheduled task: no params. Only the readable book goes, and the result
	// says the other three were held back, by reason, rather than reading as a run
	// that had nothing to do.
	result := run(libraryOrganizeParams{})
	require.Equal(t, 1, result["organized"], "result: %v", result)
	require.Equal(t, 3, result["held_total"], "result: %v", result)
	require.Equal(t, map[string]int{organizer.OutcomeUnreadableAudio: 3}, result["held"], "result: %v", result)
	require.Equal(t, 0, result["failed"], "result: %v", result)
	require.True(t, touched(good), "the book with a measured duration must be organized, or this test cannot tell a held book from a run that did nothing")
	require.False(t, touched(nightlyHeld), "the nightly library.organize organized a book the audio gate holds back")
	require.False(t, touched(pickedHeld))
	require.False(t, touched(importHeld))

	// Import's auto_organize for one book asks for the gate: still held.
	run(libraryOrganizeParams{BookIDs: []string{importHeld.ID}, RequireReadableAudio: true})
	require.False(t, touched(importHeld), "import's auto_organize organized a book the audio gate holds back")

	// A person picking the book organizes it: their choice stands.
	run(libraryOrganizeParams{BookIDs: []string{pickedHeld.ID}})
	require.True(t, touched(pickedHeld), "an explicit organize of a named book must not be blocked by the gate")
	require.False(t, touched(nightlyHeld), "organizing one picked book must not release the others")
}

// The parameter has to survive the real enqueue path (the operations endpoint,
// the registry's stored params, the def's decode), not just a direct call of the
// core: import's auto_organize reaches the gate only through it. Two books are
// at a settled audio fault; the run that asks for the gate leaves its book where
// it is, and the same request without the parameter (a person's pick) organizes
// the other.
func TestLibraryOrganizeOp_RequireReadableAudioParamReachesTheGateThroughTheRegistry(t *testing.T) {
	if testing.Short() {
		t.Skip("runs the operations registry and the full organize pipeline")
	}
	env, cleanup := testutil.SetupIntegration(t)
	defer cleanup()

	author, err := env.Store.CreateAuthor("Some Author")
	require.NoError(t, err)
	mk := func(title string) *database.Book {
		p := filepath.Join(env.ImportDir, title+".mp3")
		require.NoError(t, os.WriteFile(p, []byte("audio-bytes-"+title), 0o644))
		b, cerr := env.Store.CreateBook(&database.Book{Title: title, FilePath: p, Format: "mp3", AuthorID: &author.ID})
		require.NoError(t, cerr)
		f := &database.BookFile{BookID: b.ID, FilePath: p, TrackNumber: 1, Format: "mp3"}
		for range database.DeepScanMaxAttempts {
			f.RecordDurationProbeFailure("probe returned 0s")
		}
		require.NoError(t, env.Store.CreateBookFile(f))
		return b
	}
	gated := mk("Hush")
	picked := mk("Knightfall")

	server := newTestServer(t, env.Store)
	require.NotNil(t, server.opRegistry)
	server.opRegistry.Start(context.Background())
	defer func() { _ = server.opRegistry.Shutdown(context.Background()) }()

	enqueue := func(params string) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/operations/v2",
			strings.NewReader(fmt.Sprintf(`{"def_id":"library.organize","params":%s}`, params)))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		server.router.ServeHTTP(w, req)
		require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
		var resp map[string]any
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		opID, ok := resp["id"].(string)
		if !ok {
			opID, ok = resp["op_id"].(string)
		}
		require.True(t, ok, "response should contain id or op_id, got: %v", resp)
		testutil.WaitForOp(t, env.Store, opID, 30*time.Second)
		row, gerr := env.Store.GetOperationV2(opID)
		require.NoError(t, gerr)
		require.NotNil(t, row)
		require.Equal(t, "completed", row.Status, "organize run must finish cleanly")
		return opID
	}
	moved := func(orig *database.Book) bool {
		t.Helper()
		got, gerr := env.Store.GetBookByID(orig.ID)
		require.NoError(t, gerr)
		require.NotNil(t, got)
		return got.FilePath != orig.FilePath || got.VersionGroupID != nil ||
			(got.LibraryState != nil && *got.LibraryState != "" && *got.LibraryState != "imported")
	}

	enqueue(fmt.Sprintf(`{"book_ids":[%q],"require_readable_audio":true}`, gated.ID))
	require.False(t, moved(gated), "a run enqueued with require_readable_audio organized a book the audio gate holds back")

	// A bulk run (no book ids) is gated too, and the books it holds back are on
	// the stored result of the op, by reason: that is what tells an operator why a
	// nightly run organized nothing.
	bulkID := enqueue(`{}`)
	require.False(t, moved(gated))
	require.False(t, moved(picked))
	bulkRow, err := env.Store.GetOperationV2(bulkID)
	require.NoError(t, err)
	require.NotNil(t, bulkRow.ResultData, "the organize op must store its counts as its result")
	var bulkResult struct {
		Organized int            `json:"organized"`
		Failed    int            `json:"failed"`
		HeldTotal int            `json:"held_total"`
		Held      map[string]int `json:"held"`
	}
	require.NoError(t, json.Unmarshal([]byte(*bulkRow.ResultData), &bulkResult), *bulkRow.ResultData)
	require.Equal(t, 2, bulkResult.HeldTotal, *bulkRow.ResultData)
	require.Equal(t, map[string]int{organizer.OutcomeUnreadableAudio: 2}, bulkResult.Held, *bulkRow.ResultData)
	require.Zero(t, bulkResult.Organized+bulkResult.Failed, *bulkRow.ResultData)

	enqueue(fmt.Sprintf(`{"book_ids":[%q]}`, picked.ID))
	require.True(t, moved(picked), "an explicit pick without the parameter must organize the book, or the check above proves nothing")
}

// statsWriter is a libraryOrganizeWriter that returns fixed counts and error.
type statsWriter struct {
	stats *organizer.Stats
	err   error
}

func (w statsWriter) PerformOrganize(context.Context, *OrganizeRequest, logger.Logger) (*organizer.Stats, error) {
	return w.stats, w.err
}

// The op's result carries the run's counts: what was organized and failed, the
// held books by reason (they are in neither "total" nor "failed", so without
// this a run that held every book read as one with nothing to do), and the
// destination outcomes that are not holds. The shell's SetResult gets the same
// document the core returns, on a failed or cancelled run as well as a clean one.
func TestLibraryOrganizeCoreReportsOutcomeCountsOnTheOpResult(t *testing.T) {
	stats := &organizer.Stats{
		Organized: 4, ReOrganized: 2, AlreadyCorrect: 7, Skipped: 1, Failed: 3, Total: 17,
		Held: map[string]int{organizer.OutcomeUnreadableAudio: 5, organizer.OutcomePlaceholderSkipped: 2},
		Collisions: map[string]int{
			organizer.OutcomeUnreadableAudio:    5,
			organizer.OutcomePlaceholderSkipped: 2,
			"adopted":                           3,
		},
	}
	want := map[string]any{
		"organized": 4, "re_organized": 2, "already_correct": 7, "skipped": 1, "failed": 3, "total": 17,
		"held_total": 7,
		"held":       map[string]int{organizer.OutcomeUnreadableAudio: 5, organizer.OutcomePlaceholderSkipped: 2},
		"conflicts":  map[string]int{"adopted": 3},
	}
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"clean run", nil},
		{"failed run", fmt.Errorf("organize failed for all books")},
		{"cancelled run", organizer.ErrOrganizeCanceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stored any
			env := libraryOrganizeEnv{
				t7Env: t7Env{
					Log:       func(slog.Level, string, ...slog.Attr) {},
					SetResult: func(v any) error { stored = v; return nil },
				},
				Writer: statsWriter{stats: stats, err: tc.err},
			}
			got, err := libraryOrganizeCore(context.Background(), libraryOrganizeParams{}, env)
			if tc.err == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, tc.err)
			}
			require.Equal(t, want, got)
			require.Equal(t, want, stored, "the shell's SetResult must get the same document")
		})
	}

	t.Run("conflicts keep the books that ended in an outcome the filter also held", func(t *testing.T) {
		// 3 books in unreadable_audio: 2 held by the filter before the run, 1
		// skipped by the per-book re-check during it. Only the third is a conflict;
		// the old rule dropped the whole outcome as soon as any book was held.
		got := organizeResult(&organizer.Stats{
			Total:      5,
			Skipped:    1,
			Held:       map[string]int{organizer.OutcomeUnreadableAudio: 2},
			Collisions: map[string]int{organizer.OutcomeUnreadableAudio: 3, organizer.OutcomeLeftFolderScope: 1},
		})
		require.Equal(t, map[string]int{
			organizer.OutcomeUnreadableAudio: 1,
			organizer.OutcomeLeftFolderScope: 1,
		}, got["conflicts"])
		require.Equal(t, 2, got["held_total"])

		// A folder-scope skip under an outcome the load also held.
		scoped := organizeResult(&organizer.Stats{
			Held:       map[string]int{organizer.OutcomeLeftFolderScope: 1},
			Collisions: map[string]int{organizer.OutcomeLeftFolderScope: 2},
		})
		require.Equal(t, map[string]int{organizer.OutcomeLeftFolderScope: 1}, scoped["conflicts"])

		onlyHeld := organizeResult(&organizer.Stats{
			Held:       map[string]int{organizer.OutcomeUnreadableAudio: 2},
			Collisions: map[string]int{organizer.OutcomeUnreadableAudio: 2},
		})
		require.NotContains(t, onlyHeld, "conflicts", "books only the filter held are not conflicts")
	})

	t.Run("nothing held is an explicit zero, and no stats means no result", func(t *testing.T) {
		got := organizeResult(&organizer.Stats{Organized: 1, Total: 1})
		require.Equal(t, 0, got["held_total"])
		require.NotContains(t, got, "held")
		require.NotContains(t, got, "conflicts")

		var stored any
		env := libraryOrganizeEnv{
			t7Env:  t7Env{Log: func(slog.Level, string, ...slog.Attr) {}, SetResult: func(v any) error { stored = v; return nil }},
			Writer: statsWriter{err: fmt.Errorf("refused before organizing")},
		}
		result, err := libraryOrganizeCore(context.Background(), libraryOrganizeParams{}, env)
		require.Error(t, err)
		require.Nil(t, result)
		require.Nil(t, stored, "a run that failed before organizing anything has no counts to store")
	})
}
