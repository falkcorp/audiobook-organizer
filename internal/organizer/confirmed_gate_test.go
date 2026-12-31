// file: internal/organizer/confirmed_gate_test.go
// guid: 66256157-f2ad-47d4-861f-676353f8e587

package organizer

import (
	"os"
	"path/filepath"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/stretchr/testify/require"
)

func markMatched(t *testing.T, store *database.PebbleStore, id string) {
	t.Helper()
	_, err := store.ModifyBook(id, func(b *database.Book) error { b.MetadataReviewStatus = new("matched"); return nil })
	require.NoError(t, err)
}

func editTitle(t *testing.T, store *database.PebbleStore, id string) {
	t.Helper()
	require.NoError(t, store.UpsertMetadataFieldState(&database.MetadataFieldState{BookID: id, Field: database.FieldKeyTitle, OverrideValue: new(`"Mine"`)}))
}

// An automatic run files only books that were matched or edited by hand,
// whether it would copy them in or rename them in place. A run over books a
// person picked files them all.
func TestPerformOrganize_RequireConfirmedMetadata(t *testing.T) {
	svc, store, root := setupInPlace(t)
	config.SetForTest(func(c *config.Config) { c.OrganizationStrategy = "copy"; c.FileNamingPattern = "{title} {track}" })
	svc.ApplyOrganizedFileMetadata = func(*database.Book, string) {}
	matched := audioGateBook(t, store, "matched", secs(3600), 3600, 0)
	edited := audioGateBook(t, store, "edited", secs(3600), 3600, 0)
	fresh := audioGateBook(t, store, "fresh", secs(3600), 3600, 0)
	misfiled := audioGateBookInLibrary(t, store, root, "misfiled", secs(3600), 3600, 0)
	noAuthor := addInPlaceBook(t, store, "noauthor", "No Author", filepath.Join(t.TempDir(), "n.mp3"), filled(100, 1), nil, 0)
	for i, b := range []*database.Book{matched, edited, fresh, misfiled} {
		require.NoError(t, os.WriteFile(b.FilePath, filled(100, byte(10+i)), 0o644)) // four recordings, not copies of one
		_, err := store.ModifyBook(b.ID, func(row *database.Book) error { row.Title = "Title " + b.ID; return nil })
		require.NoError(t, err)
	}
	markMatched(t, store, matched.ID)
	editTitle(t, store, edited.ID)
	ids := []string{matched.ID, edited.ID, fresh.ID, misfiled.ID, noAuthor.ID}

	stats, err := svc.PerformOrganizeStats(t.Context(), &Request{BookIDs: ids, RequireConfirmedMetadata: true, LockBooksAgainstScan: true}, &noopLogger{})
	require.NoError(t, err)
	require.Equal(t, 2, stats.Organized, "%+v", stats)
	require.Equal(t, map[string]int{OutcomeNeedsMetadata: 3}, stats.Held)
	for _, b := range []*database.Book{fresh, misfiled} {
		got, err := store.GetBookByID(b.ID)
		require.NoError(t, err)
		require.Equal(t, b.FilePath, got.FilePath)
		require.True(t, AwaitsFirstPlacement(got))
	}
	held, err := store.ListHeldImports(t.Context())
	require.NoError(t, err)
	require.Empty(t, held, "a bulk run fills the Review page")

	stats, err = svc.PerformOrganizeStats(t.Context(), &Request{BookIDs: []string{fresh.ID, misfiled.ID}}, &noopLogger{})
	require.NoError(t, err)
	require.Equal(t, 2, stats.Organized+stats.ReOrganized)
}

// A book already where its details put it is stamped as before.
func TestFilter_ConfirmedGateLeavesCorrectBooksAlone(t *testing.T) {
	svc, store, _ := setupInPlace(t)
	b := audioGateBook(t, store, "placed", secs(3600), 3600, 0)
	target := targetFor(t, svc, b)
	b.FilePath = target
	_, correct, held := svc.filterBooksNeedingOrganization([]database.Book{*b}, &noopLogger{}, filterOptions{requireConfirmed: true})
	require.Len(t, correct, 1)
	require.Empty(t, held.counts())
}

// The scan hook's runs keep the list for the Review page. The record outlasts
// the release until the book is placed: a scan places a book after its first
// week only because it was waiting for its details.
func TestConfirmedGate_ReviewList(t *testing.T) {
	svc, store, _ := setupInPlace(t)
	b := audioGateBook(t, store, "waits", secs(3600), 3600, 0)
	run := func() []database.Book {
		got, err := store.GetBookByID(b.ID)
		require.NoError(t, err)
		todo, _, _ := svc.filterBooksNeedingOrganization([]database.Book{*got}, &noopLogger{},
			filterOptions{requireConfirmed: true, requireReadableAudio: true, keepPlacedBooks: true})
		return todo
	}
	rec := func() (database.HeldImport, bool) {
		all, err := store.ListHeldImports(t.Context())
		require.NoError(t, err)
		h, ok := all["book:"+b.ID]
		return h, ok
	}
	require.Empty(t, run())
	h, ok := rec()
	require.True(t, ok)
	require.True(t, h.NeedsMetadata())

	markMatched(t, store, b.ID)
	require.Len(t, run(), 1)
	_, ok = rec()
	require.True(t, ok)

	_, err := store.ModifyBook(b.ID, func(b *database.Book) error { b.LibraryState = new("organized"); return nil })
	require.NoError(t, err)
	run()
	_, ok = rec()
	require.False(t, ok, "a placed book is still listed")
}

// A match taken back after the filter chose the book stops its organize.
func TestOrganizeBooks_ConfirmationIsReadAgainUnderTheLock(t *testing.T) {
	svc, store, _ := setupInPlace(t)
	b := audioGateBook(t, store, "undone", secs(3600), 3600, 0)
	stats := svc.organizeBooksHeld(t.Context(), []database.Book{*b}, nil, &noopLogger{}, "", true, nil, nil, &runRecheck{confirmed: true})
	require.Equal(t, 1, stats.Skipped)
	require.Equal(t, 1, stats.Collisions[OutcomeNeedsMetadata])
}
