// file: internal/scanner/owner_whole_test.go
// guid: 16b2e748-859e-42f3-bd93-45521a6857a7

package scanner

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/stretchr/testify/require"
)

// ownersFixture is a splitFolderFixture scanned as a run does it: the walk over
// every folder under dir, then the workers.
type ownersFixture struct {
	*splitFolderFixture
	base time.Time
}

func newOwnersFixture(t *testing.T) *ownersFixture {
	f := &ownersFixture{newSplitFolderFixture(t), time.Now().Add(-48 * time.Hour)}
	config.SetForTest(func(c *config.Config) { c.SupportedExtensions = []string{".mp3", ".m4b"} })
	return f
}

func (f *ownersFixture) file(t *testing.T, name, album, publisher string) string {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(f.dir, name)), 0o755))
	return f.write(t, name, album, publisher, f.base)
}

// walk is one incremental scan. It returns what the walk made, how many books the
// save refused, and the files held for review by kind.
func (f *ownersFixture) walk(t *testing.T) (books []Book, refused int, held map[string][]string) {
	t.Helper()
	cache, err := f.store.GetScanCacheMap()
	require.NoError(t, err)
	release := AcquireScanCache(cache)
	defer release()
	skips := &OwnershipSkips{}
	ctx, deferrals, _ := withScanDeferrals(withOwnershipSkips(context.Background(), skips))
	books, err = ScanDirectoryParallel(ctx, f.dir, 2, logger.New("test"))
	require.NoError(t, err)
	require.NoError(t, ProcessBooksParallel(ctx, books, 2, nil, logger.New("test")))
	held = map[string][]string{}
	for _, r := range deferrals.held.records() {
		for _, n := range r.Notes {
			held[n.Kind] = append(held[n.Kind], n.Files...)
		}
	}
	return books, skips.Total(), held
}

// everything is what no read may change: where each book is and which rows it has.
func (f *ownersFixture) everything(t *testing.T) map[string][]string {
	t.Helper()
	all, err := f.store.GetAllBooksCore(0, 0)
	require.NoError(t, err)
	out := map[string][]string{}
	for _, b := range all {
		rows, err := f.store.GetBookFiles(b.ID)
		require.NoError(t, err)
		out[b.ID] = []string{b.FilePath}
		for _, r := range rows {
			out[b.ID] = append(out[b.ID], fmt.Sprintf("%s %s %d", r.ID, r.FilePath, r.TrackNumber))
		}
	}
	return out
}

func wholeReads(books []Book) (ids []string) {
	for _, b := range books {
		if b.handBack.whole {
			ids = append(ids, b.handBack.bookID)
		}
	}
	return ids
}

// TestOwnersAreReadWhole: each case is a folder the save refused on every scan,
// with a book that owns files of it and is flagged for a rescan. The book is read,
// once, with nothing moved, and the next scan has nothing left to read.
func TestOwnersAreReadWhole(t *testing.T) {
	for _, tc := range []struct {
		name string
		// make returns the flagged book.
		make func(t *testing.T, f *ownersFixture) string
		held map[string][]string
	}{
		{name: "chapters in two folders", make: func(t *testing.T, f *ownersFixture) string {
			var files []string
			for i := 1; i <= 6; i++ {
				folder := "Early"
				if i > 3 {
					folder = "Late"
				}
				files = append(files, f.file(t, fmt.Sprintf("%s/Hush %02d.mp3", folder, i), "Hush", "Gotham Press"))
			}
			return f.book(t, "Hush", files[0], files...)
		}},
		{name: "a lone file of a book in another folder", make: func(t *testing.T, f *ownersFixture) string {
			a := f.file(t, "Hush/Hush.mp3", "Hush", "Gotham Press")
			b := f.file(t, "Extras/Epilogue.mp3", "Hush", "Gotham Press")
			return f.book(t, "Hush", a, a, b)
		}},
		{name: "two formats in the folder it is stored at", make: func(t *testing.T, f *ownersFixture) string {
			var files []string
			for i := 1; i <= 3; i++ {
				files = append(files, f.file(t, fmt.Sprintf("Hush/Hush %02d.mp3", i), "Hush", "Gotham Press"))
			}
			for _, part := range []string{"A", "B", "C"} {
				files = append(files, f.file(t, "Hush/"+part+" side.m4b", "Another Night", "Gotham Press"))
			}
			return f.book(t, "Hush", filepath.Join(f.dir, "Hush"), files...)
		}},
		{name: "a file that is gone but not flagged", make: func(t *testing.T, f *ownersFixture) string {
			var files []string
			for i := 1; i <= 4; i++ {
				files = append(files, f.file(t, fmt.Sprintf("Hush/Hush %02d.mp3", i), "Hush", "Gotham Press"))
			}
			require.NoError(t, os.Remove(files[3]))
			return f.book(t, "Hush", files[0], files...)
		}},
		{name: "another book has a record of every file", make: func(t *testing.T, f *ownersFixture) string {
			var files []string
			for i := 1; i <= 3; i++ {
				files = append(files, f.file(t, fmt.Sprintf("Hush/Hush %02d.mp3", i), "Hush", "Gotham Press"))
			}
			f.book(t, "Hush, stored elsewhere", filepath.Join(f.dir, "Gone", "Hush.mp3"), files...)
			return f.book(t, "Hush", filepath.Join(f.dir, "Hush"), files...)
		}},
		{name: "a different book is stored at the first file", make: func(t *testing.T, f *ownersFixture) string {
			var files []string
			for i := 1; i <= 3; i++ {
				files = append(files, f.file(t, fmt.Sprintf("Hush/Hush %02d.mp3", i), "Hush", "Gotham Press"))
			}
			f.book(t, "Not Hush", files[0])
			return f.book(t, "Hush", files[1], files...)
		}},
		{name: "a new file beside part of the book", held: map[string][]string{database.HeldMaybeNew: {"Hush 04.mp3"}},
			make: func(t *testing.T, f *ownersFixture) string {
				var files []string
				for i := 1; i <= 3; i++ {
					files = append(files, f.file(t, fmt.Sprintf("Hush/Hush %02d.mp3", i), "Hush", "Gotham Press"))
				}
				f.file(t, "Hush/Hush 04.mp3", "Hush", "Gotham Press")
				files = append(files, f.file(t, "Extras/Epilogue.mp3", "Epilogue", "Gotham Press"))
				return f.book(t, "Hush", files[0], files...)
			}},
		{name: "a trashed book's file beside the book", make: func(t *testing.T, f *ownersFixture) string {
			var files []string
			for i := 1; i <= 4; i++ {
				files = append(files, f.file(t, fmt.Sprintf("Hush/Hush %02d.mp3", i), "Hush", "Gotham Press"))
			}
			trashed := f.book(t, "Hush 04", files[3], files[3])
			_, err := f.store.ModifyBook(trashed, func(b *database.Book) error { b.MarkedForDeletion = new(true); return nil })
			require.NoError(t, err)
			return f.book(t, "Hush", files[0], files[:3]...)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOwnersFixture(t)
			id := tc.make(t, f)
			require.NoError(t, f.store.MarkNeedsRescan(id))
			before := f.everything(t)

			books, refused, held := f.walk(t)
			require.Zero(t, refused, "the save refused a book")
			require.Equal(t, []string{id}, wholeReads(books), "the owner must be read once")
			require.False(t, f.needsRescan(t, id), "the owner is still flagged for a rescan")
			require.Equal(t, "Gotham Press", f.publisher(t, id), "the owner's tags were not read")
			if tc.held == nil {
				tc.held = map[string][]string{}
			}
			require.Equal(t, tc.held, held)
			require.Equal(t, before, f.everything(t), "a book or a file record was created, moved or removed")

			books, refused, _ = f.walk(t)
			require.Zero(t, refused)
			require.Empty(t, wholeReads(books), "an unchanged book is read again")
			require.Equal(t, before, f.everything(t))
		})
	}
}

// TestOwnersNotReadableAreLeftForReview: the owner cannot be read from its own
// records, so the save refuses the group as before and it goes on the review list.
func TestOwnersNotReadableAreLeftForReview(t *testing.T) {
	setup := func(t *testing.T) (f *ownersFixture, files []string) {
		f = newOwnersFixture(t)
		for i := 1; i <= 3; i++ {
			files = append(files, f.file(t, fmt.Sprintf("Hush/Hush %02d.mp3", i), "Hush", "Gotham Press"))
		}
		return f, append(files, f.file(t, "Late/Epilogue.mp3", "Epilogue", "Gotham Press"))
	}
	check := func(t *testing.T, f *ownersFixture, id string) {
		require.NoError(t, f.store.MarkNeedsRescan(id))
		before := f.everything(t)
		books, refused, held := f.walk(t)
		require.Empty(t, wholeReads(books))
		require.NotZero(t, refused)
		require.Subset(t, held[database.HeldUnclear], []string{"Hush 01.mp3", "Hush 02.mp3", "Hush 03.mp3"})
		require.True(t, f.needsRescan(t, id))
		require.Equal(t, before, f.everything(t))
	}
	t.Run("its path is gone", func(t *testing.T) {
		f, files := setup(t)
		check(t, f, f.book(t, "Hush", filepath.Join(f.dir, "Gone"), files...))
	})
	t.Run("another file of it is still downloading", func(t *testing.T) {
		f, files := setup(t)
		SetUnfinishedDownloadsSource(func(context.Context, logger.Logger) ([]string, error) { return []string{files[3]}, nil })
		t.Cleanup(func() { SetUnfinishedDownloadsSource(nil) })
		check(t, f, f.book(t, "Hush", files[0], files...))
	})
}

// TestCoalescedChaptersStayWithTheirBooks: chapter folders are joined by their
// names alone, after the owners were asked. The books that own the files keep them.
func TestCoalescedChaptersStayWithTheirBooks(t *testing.T) {
	f := newOwnersFixture(t)
	config.SetForTest(func(c *config.Config) { c.CoalesceShatteredSiblings = true })
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { c.CoalesceShatteredSiblings = false }) })
	var ids []string
	for i := 1; i <= 3; i++ {
		p := f.file(t, fmt.Sprintf("Hush/Hush - %d/Hush.mp3", i), "", "Gotham Press")
		ids = append(ids, f.book(t, fmt.Sprintf("Hush %d", i), p, p))
		require.NoError(t, f.store.MarkNeedsRescan(ids[i-1]))
	}
	require.Len(t, coalesceShatteredSiblings(context.Background(), []Book{
		{FilePath: "/x/Hush/Hush - 1/Hush.mp3"}, {FilePath: "/x/Hush/Hush - 2/Hush.mp3"}}), 1,
		"precondition: files no book owns are joined")
	before := f.everything(t)

	_, refused, _ := f.walk(t)
	require.Zero(t, refused)
	for _, id := range ids {
		require.False(t, f.needsRescan(t, id))
	}
	require.Equal(t, before, f.everything(t))
}

// TestOwnersReadWholeKeepTheirDetails: what a person or a match put on the book
// stays, for a listed and for a hidden owner, and only empty fields are filled. A
// trashed or merged-away book with records of the same files is not written at all.
func TestOwnersReadWholeKeepTheirDetails(t *testing.T) {
	for _, hidden := range []bool{false, true} {
		t.Run(fmt.Sprintf("hidden=%v", hidden), func(t *testing.T) {
			f := newOwnersFixture(t)
			var files []string
			for i := 1; i <= 4; i++ {
				folder := []string{"Early", "Late"}[(i-1)/2]
				files = append(files, f.file(t, fmt.Sprintf("%s/Hush %02d.mp3", folder, i), "Other Album", "Gotham Press"))
			}
			trashed := f.book(t, "Trashed", filepath.Join(f.dir, "Early"), files...)
			merged := f.book(t, "Merged", filepath.Join(f.dir, "Late"), files...)
			author, err := f.store.CreateAuthor("Jeph Loeb")
			require.NoError(t, err)
			series, err := f.store.CreateSeries("Batman", &author.ID)
			require.NoError(t, err)
			id := f.book(t, "Batman: Hush", files[0], files...)
			_, err = f.store.ModifyBook(id, func(b *database.Book) error {
				b.AuthorID, b.SeriesID, b.SeriesSequence = &author.ID, &series.ID, new(3)
				b.Narrator, b.Publisher, b.Language, b.ASIN = new("Jim Dale"), new("DC"), new("en"), new("B00ABCDEFG")
				b.Duration, b.LibraryState, b.IsPrimaryVersion = new(4321), new("organized"), new(!hidden)
				return nil
			})
			require.NoError(t, err)
			_, err = f.store.ModifyBook(trashed, func(b *database.Book) error { b.MarkedForDeletion = new(true); return nil })
			require.NoError(t, err)
			_, err = f.store.ModifyBook(merged, func(b *database.Book) error { b.MergedIntoBookID = &id; return nil })
			require.NoError(t, err)
			require.NoError(t, f.store.MarkNeedsRescan(id))
			get := func(id string) *database.Book {
				b, err := f.store.GetBookByID(id)
				require.NoError(t, err)
				return b
			}
			before, t0, m0 := get(id), get(trashed), get(merged)

			books, refused, _ := f.walk(t)
			require.Zero(t, refused)
			require.Equal(t, []string{id}, wholeReads(books))
			require.False(t, f.needsRescan(t, id), "precondition: the book was read")
			after := get(id)
			changed := map[string]bool{}
			a, b := asMap(t, before), asMap(t, after)
			for k := range b {
				if fmt.Sprint(a[k]) != fmt.Sprint(b[k]) {
					changed[k] = true
				}
			}
			for k := range a {
				if _, ok := b[k]; !ok {
					changed[k] = true
				}
			}
			require.Equal(t, before.FilePath, after.FilePath)
			for _, k := range []string{"title", "author_id", "series_id", "series_sequence", "narrator", "publisher",
				"language", "asin", "duration", "library_state", "is_primary_version", "file_path"} {
				require.False(t, changed[k], "%s was changed: %v -> %v", k, a[k], b[k])
			}
			require.Equal(t, t0, get(trashed), "the trashed book was written")
			require.Equal(t, m0, get(merged), "the merged-away book was written")
		})
	}
}

func asMap(t *testing.T, b *database.Book) map[string]any {
	t.Helper()
	raw, err := json.Marshal(b)
	require.NoError(t, err)
	m := map[string]any{}
	require.NoError(t, json.Unmarshal(raw, &m))
	return m
}
