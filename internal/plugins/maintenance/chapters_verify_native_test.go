// file: internal/plugins/maintenance/chapters_verify_native_test.go
// version: 1.0.0
// guid: 0b6f3d2e-8a41-4c57-9e1d-5f2a7c94b318
// last-edited: 2026-12-07

package maintenance

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/stretchr/testify/require"
)

// cvT6G4Store is the group 4 store over a cvStore: the reads chapters-verify's
// cohort selection makes come from the fixture, every other read is zero.
type cvT6G4Store struct {
	zeroT6G4Store
	cv *cvStore
}

func (s cvT6G4Store) ListBookIDs() ([]string, error)                { return s.cv.ListBookIDs() }
func (s cvT6G4Store) GetAllSeries() ([]database.Series, error)      { return s.cv.GetAllSeries() }
func (s cvT6G4Store) GetBookByID(id string) (*database.Book, error) { return s.cv.GetBookByID(id) }
func (s cvT6G4Store) GetBookFiles(id string) ([]database.BookFile, error) {
	return s.cv.GetBookFiles(id)
}
func (s cvT6G4Store) GetChaptersForBook(id string) ([]database.Chapter, error) {
	return s.cv.chaptersOf(id)
}

// cvNativeDeps is the group 4 deps of a chapters-verify native run over cv, with
// a writer that records the calls the run makes.
func cvNativeDeps(t *testing.T, cv *cvStore) (t6g4Deps, *t6g4Calls) {
	t.Helper()
	deps, _ := fakeT6G4Deps(t)
	rec := &t6g4Calls{}
	deps.Store = cvT6G4Store{cv: cv}
	deps.GuardTags = cv
	deps.NewWriter = func(tasks.Writer) t6g4Writer { return recT6G4Writer{rec: rec} }
	return deps, rec
}

// cvRealFiles points every fixture book's file at a real file: the native run
// checks a file is on this server (chaptersBackfillResolves) before planning it.
func cvRealFiles(t *testing.T, cv *cvStore) {
	t.Helper()
	dir := t.TempDir()
	for id, files := range cv.files {
		for i := range files {
			files[i].FilePath = filepath.Join(dir, id+".m4b")
			require.NoError(t, os.WriteFile(files[i].FilePath, []byte("audio"), 0o600))
		}
		cv.books[id].FilePath = files[0].FilePath
	}
}

// A preview through the native kind plans the cohort from the group's store,
// reports its cost, opens no journal and makes no writer call.
func TestChaptersVerifyNative_PreviewPlansThroughTheGroupStore(t *testing.T) {
	cv := newCVStore()
	cv.add("bk-a", "The Long Halloween", 5)
	cv.add("bk-b", "The Killing Joke", 3)
	cvRealFiles(t, cv)
	deps, rec := cvNativeDeps(t, cv)
	d := t6g4KindByName(t, t6g4KindsUnchecked(deps, nil), chaptersVerifyKind)
	_, rc := newT6G4RC(chaptersVerifyKind, tasks.ModePreview, &t6g4RunWriter{})
	raw, err := runT6G4Kind(t, d, rc, `{"limit":5}`)
	require.NoError(t, err)
	var res chaptersVerifyResult
	require.NoError(t, json.Unmarshal(raw, &res))
	require.True(t, res.DryRun)
	require.Equal(t, 5, res.Limit)
	require.Equal(t, 2, res.Selected)
	require.Equal(t, 8, res.Windows)
	require.Equal(t, map[string]int{chaptersVerifyPlanned: 2}, res.Outcomes)
	require.False(t, res.Journal)
	require.Empty(t, rec.all(), "a preview makes no writer call")
}

// The cohort caps are refused by the native run too, never trimmed.
func TestChaptersVerifyNative_CohortCapsAreRefused(t *testing.T) {
	deps, _ := cvNativeDeps(t, newCVStore())
	d := t6g4KindByName(t, t6g4KindsUnchecked(deps, nil), chaptersVerifyKind)
	for _, params := range []string{`{"limit":201}`, `{"limit":-1}`, `{"limit":3,"book_ids":["bk-a"]}`} {
		_, rc := newT6G4RC(chaptersVerifyKind, tasks.ModePreview, &t6g4RunWriter{})
		_, err := runT6G4Kind(t, d, rc, params)
		require.Error(t, err, params)
	}
}

// A live run opens the whisper journal through the gated writer (its one
// write), then refuses before the library is read when no worker can take
// timed path jobs (none is configured in a test).
func TestChaptersVerifyNative_LiveOpensTheJournalThroughTheWriter(t *testing.T) {
	cv := newCVStore()
	cv.add("bk-a", "The Long Halloween", 3)
	deps, rec := cvNativeDeps(t, cv)
	d := t6g4KindByName(t, t6g4KindsUnchecked(deps, nil), chaptersVerifyKind)
	_, rc := newT6G4RC(chaptersVerifyKind, tasks.ModeLive, &t6g4RunWriter{})
	_, err := runT6G4Kind(t, d, rc, `{}`)
	require.ErrorContains(t, err, "no whisper worker")
	require.Equal(t, []string{"OpenWhisperJournal"}, rec.all())
	require.Zero(t, cv.listed.Load(), "the preflight refuses before the library is read")
}
