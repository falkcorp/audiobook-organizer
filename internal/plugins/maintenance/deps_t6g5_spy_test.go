// file: internal/plugins/maintenance/deps_t6g5_spy_test.go
// version: 0.1.0
// guid: 7e3b1d94-5a60-4c28-8f17-d2a9c4e06b35
// last-edited: 2026-11-28

package maintenance

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/itunes"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
)

// The group-5 store methods whose signature a sibling shares (DeleteBook,
// RecomputeBookAggregates and DeleteMetadataCache are all func(string) error).
// Each records itself and does not run, so a writer method that reached a sibling
// shows as the wrong name in the one list.
func (s *opsRecSpy) CreateBook(b *database.Book) (*database.Book, error) {
	s.rec.add("ops.CreateBook(%s)", b.Title)
	return b, nil
}
func (s *opsRecSpy) CreateNarrator(name string) (*database.Narrator, error) {
	s.rec.add("ops.CreateNarrator(%s)", name)
	return &database.Narrator{Name: name}, nil
}
func (s *opsRecSpy) DeleteNarrator(id int) error { s.rec.add("ops.DeleteNarrator(%d)", id); return nil }
func (s *opsRecSpy) DeleteBook(id string) error  { s.rec.add("ops.DeleteBook(%s)", id); return nil }
func (s *opsRecSpy) DeleteBookFilesByIDs(refs []database.BookFileRef) ([]database.BookFile, error) {
	s.rec.add("ops.DeleteBookFilesByIDs(%d)", len(refs))
	return nil, nil
}
func (s *opsRecSpy) ModifyBookFile(bookID, fileID string, _ func(*database.BookFile) error) (*database.BookFile, error) {
	s.rec.add("ops.ModifyBookFile(%s,%s)", bookID, fileID)
	return &database.BookFile{}, nil
}
func (s *opsRecSpy) UpdateBook(id string, _ *database.Book) (*database.Book, error) {
	s.rec.add("ops.UpdateBook(%s)", id)
	return &database.Book{ID: id}, nil
}
func (s *opsRecSpy) UpdateBookFiles(_ context.Context, files []*database.BookFile, _ func(int, bool)) (int, error) {
	s.rec.add("ops.UpdateBookFiles(%d)", len(files))
	return 0, nil
}
func (s *opsRecSpy) RecomputeBookAggregates(id string) error {
	s.rec.add("ops.RecomputeBookAggregates(%s)", id)
	return nil
}
func (s *opsRecSpy) MoveBookFilesToBook(ids []string, from, to string) error {
	s.rec.add("ops.MoveBookFilesToBook(%d,%s,%s)", len(ids), from, to)
	return nil
}
func (s *opsRecSpy) MoveBookFilesToBookBulk(moves []database.BookFileMove, to string) error {
	s.rec.add("ops.MoveBookFilesToBookBulk(%d,%s)", len(moves), to)
	return nil
}
func (s *opsRecSpy) ReassignExternalID(source, externalID, newBookID string) error {
	s.rec.add("ops.ReassignExternalID(%s,%s,%s)", source, externalID, newBookID)
	return nil
}
func (s *opsRecSpy) SetBookAuthors(bookID string, a []database.BookAuthor) error {
	s.rec.add("ops.SetBookAuthors(%s,%d)", bookID, len(a))
	return nil
}
func (s *opsRecSpy) SetBookNarrators(bookID string, n []database.BookNarrator) error {
	s.rec.add("ops.SetBookNarrators(%s,%d)", bookID, len(n))
	return nil
}
func (s *opsRecSpy) SetUserPreferenceForUser(userID, key, value string) error {
	s.rec.add("ops.SetUserPreferenceForUser(%s,%s,%s)", userID, key, value)
	return nil
}

// g5CacheSpy is the metadata cache behind DeleteMetadataCache, which the host
// serves and the store does not.
type g5CacheSpy struct {
	database.MetadataCacheStore
	rec *storeRec
}

func (s *g5CacheSpy) DeleteMetadataCache(bookID string) error {
	s.rec.add("cache.DeleteMetadataCache(%s)", bookID)
	return nil
}

// Every direct pass-through of the group-5 writer reaches the store method of the
// same name, with its arguments, on the store it belongs to. The ones the swap
// would be silent for: DeleteBook, RecomputeBookAggregates and DeleteMetadataCache
// share func(string) error; MoveBookFilesToBook and its Bulk form; and the two
// Set* people writers.
func TestBooksT6G5Writer_EveryDirectCallReachesTheStoreMethodOfTheSameName(t *testing.T) {
	s, h, id := g5Fixture(t)
	rec := &storeRec{}
	h.cache = &g5CacheSpy{MetadataCacheStore: s, rec: rec}
	w := newT6G5Deps(&opsRecSpy{OpsStore: s, rec: rec}, h, g5TestKey).NewWriter(&booksGateRecorder{})

	want := map[string]string{
		"CreateBook":               "ops.CreateBook(Year One)",
		"CreateNarrator":           "ops.CreateNarrator(Selina Kyle)",
		"DeleteNarrator":           "ops.DeleteNarrator(424242)",
		"DeleteBook":               "ops.DeleteBook(" + id + ")",
		"DeleteBookFilesByIDs":     "ops.DeleteBookFilesByIDs(0)",
		"DeleteMetadataCache":      "cache.DeleteMetadataCache(" + id + ")",
		"ModifyBookFile":           "ops.ModifyBookFile(" + id + ",nofile)",
		"UpdateBook":               "ops.UpdateBook(" + id + ")",
		"UpdateBookFiles":          "ops.UpdateBookFiles(0)",
		"RecomputeBookAggregates":  "ops.RecomputeBookAggregates(" + id + ")",
		"MoveBookFilesToBook":      "ops.MoveBookFilesToBook(0," + id + "," + id + ")",
		"MoveBookFilesToBookBulk":  "ops.MoveBookFilesToBookBulk(0," + id + ")",
		"ReassignExternalID":       "ops.ReassignExternalID(src,ext," + id + ")",
		"SetBookAuthors":           "ops.SetBookAuthors(" + id + ",0)",
		"SetBookNarrators":         "ops.SetBookNarrators(" + id + ",0)",
		"SetUserPreferenceForUser": "ops.SetUserPreferenceForUser(user,k,v)",
	}
	calls := g5Calls(id)
	// The calls whose arguments g5Calls leaves empty or equal (one book id for
	// source and target, nil lists): a swapped or dropped argument would pass them.
	calls["MoveBookFilesToBook"] = func(w t6g5Writer) error {
		return w.MoveBookFilesToBook([]string{"file-a", "file-b"}, "book-src", "book-dst")
	}
	calls["MoveBookFilesToBookBulk"] = func(w t6g5Writer) error {
		return w.MoveBookFilesToBookBulk([]database.BookFileMove{{FileIDs: []string{"file-a"}, SourceBookID: "book-src"}}, "book-dst")
	}
	calls["SetBookAuthors"] = func(w t6g5Writer) error {
		return w.SetBookAuthors(id, []database.BookAuthor{{BookID: id, AuthorID: 1}, {BookID: id, AuthorID: 2}})
	}
	calls["SetBookNarrators"] = func(w t6g5Writer) error {
		return w.SetBookNarrators(id, []database.BookNarrator{{BookID: id, NarratorID: 1}})
	}
	calls["DeleteBookFilesByIDs"] = func(w t6g5Writer) error {
		_, err := w.DeleteBookFilesByIDs([]database.BookFileRef{{}, {}, {}})
		return err
	}
	calls["UpdateBookFiles"] = func(w t6g5Writer) error {
		_, err := w.UpdateBookFiles(context.Background(), []*database.BookFile{{}, {}}, nil)
		return err
	}
	want["MoveBookFilesToBook"] = "ops.MoveBookFilesToBook(2,book-src,book-dst)"
	want["MoveBookFilesToBookBulk"] = "ops.MoveBookFilesToBookBulk(1,book-dst)"
	want["SetBookAuthors"] = "ops.SetBookAuthors(" + id + ",2)"
	want["SetBookNarrators"] = "ops.SetBookNarrators(" + id + ",1)"
	want["DeleteBookFilesByIDs"] = "ops.DeleteBookFilesByIDs(3)"
	want["UpdateBookFiles"] = "ops.UpdateBookFiles(2)"
	for method, expect := range want {
		t.Run(method, func(t *testing.T) {
			rec.take()
			require.NoError(t, calls[method](w))
			require.Equal(t, []string{expect}, rec.take())
		})
	}
	// MergeBooks and CloneBookIntoLibrary are the host's services, not the store's.
	require.NoError(t, calls["MergeBooks"](w))
	require.EqualValues(t, 1, h.merges.Load())
	require.NoError(t, calls["CloneBookIntoLibrary"](w))
	require.EqualValues(t, 1, h.clones.Load())
}

// g5ClearSpy is the merge user-state store with ClearSyncMerge recorded: the one
// call CarryStateBetweenLiveBooks makes after the carry that CarryStateBeforeHardDelete
// does not. Both carry the same state, so a writer method that ran the other
// merge function does the same moves and only this call tells them apart.
type g5ClearSpy struct {
	*database.PebbleStore
	clears *[][2]string
}

func (s g5ClearSpy) ClearSyncMerge(loser, winner string) error {
	*s.clears = append(*s.clears, [2]string{loser, winner})
	return s.PebbleStore.ClearSyncMerge(loser, winner)
}

var _ merge.UserStateRepairStore = g5ClearSpy{}

// M2: the three carry methods are three different merge functions. Before a hard
// delete the redirect is the carry's (doomed -> keep) and stays; between two live
// books it is cleared both ways.
func TestBooksT6G5Writer_TheCarryMethodsRunTheirOwnMergeFunction(t *testing.T) {
	s, h, keep := g5Fixture(t)
	other, err := s.CreateBook(&database.Book{Title: "Year One", FilePath: "/lib/Year One/part1.m4b"})
	require.NoError(t, err)
	var clears [][2]string
	h.us = g5ClearSpy{PebbleStore: s, clears: &clears}
	w := g5Deps(t, s, h).NewWriter(&booksGateRecorder{})

	require.NoError(t, w.CarryStateBeforeHardDelete(keep, other.ID))
	require.Empty(t, clears, "a carry before a hard delete leaves the redirect")

	require.NoError(t, w.CarryStateBetweenLiveBooks(keep, other.ID))
	require.Equal(t, [][2]string{{other.ID, keep}, {keep, other.ID}}, clears,
		"between live books the redirect is cleared both ways")

	clears = nil
	require.NoError(t, w.CarryStateThenHardDelete(keep, other.ID, func() error { return nil }, func() error { return nil }))
	require.Empty(t, clears, "the carry-then-delete form does not clear the redirect")
}

// M6: ProbeSmartPlaylists is a dry run and writes nothing; the writer's
// ImportSmartPlaylists creates the playlist.
func TestBooksT6G5_ProbeSmartPlaylistsIsADryRunAndImportWrites(t *testing.T) {
	s, h, _ := g5Fixture(t)
	deps := g5Deps(t, s, h)
	lib := &itunes.ITLLibrary{Playlists: []itunes.ITLPlaylist{{
		PersistentID:  [8]byte{1, 2, 3, 4, 5, 6, 7, 8},
		Title:         "Gotham After Dark",
		IsSmart:       true,
		SmartCriteria: []byte("SLst"),
	}}}
	count := func() int {
		n, err := deps.Store.CountSmartPlaylists()
		require.NoError(t, err)
		return n
	}

	res := deps.Store.ProbeSmartPlaylists(lib, "bruce")
	require.Equal(t, 1, res.SmartFound)
	require.Equal(t, 1, res.Imported, "the probe counts what it would import")
	require.Equal(t, "would-import", res.Items[0].Status)
	require.Zero(t, count(), "the probe wrote a playlist")

	res = deps.NewWriter(&booksGateRecorder{}).ImportSmartPlaylists(lib, "bruce")
	require.Equal(t, 1, res.Imported)
	require.Equal(t, "imported", res.Items[0].Status)
	require.Equal(t, 1, count(), "the import did not write the playlist")
}
