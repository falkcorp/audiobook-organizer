// file: internal/server/library_organize_audio_gate_test.go
// version: 1.0.0
// guid: 4e9b7a12-c05d-4f83-b6a1-2d8f90e3c714
// last-edited: 2026-12-03

package server

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	audiobookspkg "github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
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

func (w *recordingOrganizeWriter) PerformOrganize(_ context.Context, req *OrganizeRequest, _ logger.Logger) error {
	w.got = req
	return nil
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
			require.NoError(t, libraryOrganizeCore(context.Background(), tc.p, env(w)))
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
	run := func(p libraryOrganizeParams) {
		t.Helper()
		require.NoError(t, libraryOrganizeCore(context.Background(), p, env))
	}
	touched := func(orig *database.Book) bool {
		t.Helper()
		got, gerr := store.GetBookByID(orig.ID)
		require.NoError(t, gerr)
		require.NotNil(t, got)
		return got.FilePath != orig.FilePath || got.VersionGroupID != nil ||
			(got.LibraryState != nil && *got.LibraryState != "" && *got.LibraryState != "imported")
	}

	// The scheduled task: no params. Only the readable book goes.
	run(libraryOrganizeParams{})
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
