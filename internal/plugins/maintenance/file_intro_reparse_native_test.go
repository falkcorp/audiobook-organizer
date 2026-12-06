// file: internal/plugins/maintenance/file_intro_reparse_native_test.go
// version: 1.0.0
// guid: ece2b5a2-c895-4442-be09-1b0e30c3894e
// last-edited: 2026-12-06

package maintenance

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/writer/writertest"
)

// reparseNativeRig is a real PebbleStore with one book of three files: one whose
// stored transcript is a title announcement with no parse yet, one never
// transcribed, and one whose run heard nothing. Invented text only.
func reparseNativeRig(t *testing.T) (*database.PebbleStore, string, []string) {
	t.Helper()
	s := newRepairPebble(t)
	book, err := s.CreateBook(&database.Book{Title: "Batman: Hush", FilePath: "/lib/Gotham/Batman-Hush"})
	require.NoError(t, err)
	var ids []string
	for n := 1; n <= 3; n++ {
		f := &database.BookFile{
			BookID: book.ID, FilePath: fmt.Sprintf("/lib/Gotham/Batman-Hush/%02d.m4b", n),
			FileHash: fmt.Sprintf("hush-hash-%02d", n), Duration: database.Secs(600), FileSize: 4096,
		}
		require.NoError(t, s.CreateBookFile(f))
		ids = append(ids, f.ID)
	}
	at := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	set := func(id, text, status string) {
		t.Helper()
		f, err := s.GetBookFileByID(book.ID, id)
		require.NoError(t, err)
		r := database.BookFileIntroResult{SourceHash: f.FileHash, RunOpID: "op-hush", Status: status, Done: true, At: at}
		if text != "" {
			r.Transcript = &text
		}
		_, err = s.SetBookFileIntro(book.ID, id, r)
		require.NoError(t, err)
	}
	set(ids[0], rpTitle, "unparsed")
	set(ids[2], "", "whisper_error")
	return s, book.ID, ids
}

func reparseNativeDef(t *testing.T, s *database.PebbleStore) tasks.Definition {
	t.Helper()
	return g7DefByKind(t, newT6G7Deps(G7Inputs{Reads: s, Writes: s}), reparseFileIntrosKind)
}

func runReparseNative(t *testing.T, def tasks.Definition, mode tasks.Mode, w tasks.Writer, params string) (reparseFileIntrosResult, error) {
	t.Helper()
	h, err := runT6G7Kind(t, def, mode, w, params)
	var res reparseFileIntrosResult
	if h != nil && len(h.result) > 0 {
		require.NoError(t, json.Unmarshal(h.result, &res))
	}
	return res, err
}

// A Preview run is HEAD's dry run: it reports the write a Live run would make and
// reaches no writer.
func TestReparseFileIntrosNative_PreviewWritesNothing(t *testing.T) {
	s, bookID, ids := reparseNativeRig(t)
	def := reparseNativeDef(t, s)
	w := writertest.New(def, tasks.ModePreview)
	res, err := runReparseNative(t, def, tasks.ModePreview, w, "")
	require.NoError(t, err)
	require.True(t, res.DryRun)
	require.Equal(t, 1, res.ParseWrites)
	require.Equal(t, 1, res.Unreparsable[reparseNoTranscript])
	require.Empty(t, w.Writes(), "a Preview run reached the writer")
	f, err := s.GetBookFileByID(bookID, ids[0])
	require.NoError(t, err)
	require.Nil(t, f.IntroParse, "a Preview run stored a parse")
}

// A Live run writes the parse through the run's gated writer, inside the kind's
// declared Effects, and a repeat run writes nothing.
func TestReparseFileIntrosNative_LiveWritesThroughTheGateAndRepeatsAsANoop(t *testing.T) {
	s, bookID, ids := reparseNativeRig(t)
	def := reparseNativeDef(t, s)
	w := writertest.New(def, tasks.ModeLive)
	res, err := runReparseNative(t, def, tasks.ModeLive, w, "")
	require.NoError(t, err)
	require.False(t, res.DryRun)
	require.Equal(t, 1, res.ParseWrites)
	require.Zero(t, res.Errors)
	require.Empty(t, w.Refusals(), "a write outside the declared Effects")
	require.Len(t, w.Writes(), 1, "one gated write per file whose parse changed")
	f, err := s.GetBookFileByID(bookID, ids[0])
	require.NoError(t, err)
	require.NotNil(t, f.IntroParse, "the Live run stored no parse")
	for _, id := range ids[1:] {
		f, err := s.GetBookFileByID(bookID, id)
		require.NoError(t, err)
		require.Nil(t, f.IntroParse, "a file with no transcript got a parse")
	}

	again, err := runReparseNative(t, def, tasks.ModeLive, writertest.New(def, tasks.ModeLive), "")
	require.NoError(t, err)
	require.Zero(t, again.ParseWrites, "a repeat run rewrote a current row")
}

// The run's mode comes from the start request, so a mode key in params is
// refused before anything is read or written.
func TestReparseFileIntrosNative_RefusesAModeKey(t *testing.T) {
	s, _, _ := reparseNativeRig(t)
	def := reparseNativeDef(t, s)
	w := writertest.New(def, tasks.ModeLive)
	_, err := runReparseNative(t, def, tasks.ModeLive, w, `{"dry_run":false}`)
	require.ErrorContains(t, err, "dry_run")
	require.Empty(t, w.Writes())
}

// A Live run without a store wired refuses by name.
func TestReparseFileIntrosNative_NoStoreRefuses(t *testing.T) {
	def := g7DefByKind(t, t6g7Deps{}, reparseFileIntrosKind)
	_, err := runReparseNative(t, def, tasks.ModeLive, nil, "")
	require.ErrorContains(t, err, "Store")
}
