// file: internal/audiobooks/author_with_counts_test.go
// guid: 4c72f687-fbc7-40b5-b7e5-d606da9bea07

package audiobooks

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/audience"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/stretchr/testify/require"
)

// TestAuthorWithCounts_AgreesWithTheList: for every author and audience, one
// author's row is the row the list holds for them, with the in-memory index
// and without it (the state after a restart), and absent when the list has none.
func TestAuthorWithCounts_AgreesWithTheList(t *testing.T) {
	ps, err := database.NewPebbleStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = ps.Close() })
	ps.WaitForWarmup()

	mk := func(name string) int {
		a, err := ps.CreateAuthor(name)
		require.NoError(t, err)
		return a.ID
	}
	main, co, legacy, hidden, empty := mk("Main"), mk("Co Author"), mk("Legacy"), mk("Hidden"), mk("Empty")
	_, err = ps.CreateAuthorAlias(main, "Pen Name", "pen_name")
	require.NoError(t, err)

	yes, no := true, false
	n := 0
	add := func(b database.Book, credits []int, files, missing int) {
		n++
		b.Title = fmt.Sprintf("Book %d", n)
		created, err := ps.CreateBook(&b)
		require.NoError(t, err)
		if credits != nil {
			rows := make([]database.BookAuthor, len(credits))
			for i, id := range credits {
				rows[i] = database.BookAuthor{BookID: created.ID, AuthorID: id, Position: i}
			}
			require.NoError(t, ps.SetBookAuthors(created.ID, rows))
		}
		for i := range files + missing {
			require.NoError(t, ps.CreateBookFile(&database.BookFile{
				BookID: created.ID, FilePath: fmt.Sprintf("/lib/%d/%d.mp3", n, i),
				Missing: i >= files,
			}))
		}
	}
	add(database.Book{AuthorID: &main, IsPrimaryVersion: &yes}, []int{main, co}, 3, 1)
	add(database.Book{AuthorID: &main}, []int{main}, 0, 0)                               // unversioned, no files
	add(database.Book{AuthorID: &main, IsPrimaryVersion: &yes}, []int{main}, 0, 2)       // every file missing
	add(database.Book{AuthorID: &main, IsPrimaryVersion: &no}, []int{main}, 4, 0)        // not primary
	add(database.Book{AuthorID: &main, MarkedForDeletion: &yes}, []int{main}, 4, 0)      // trashed
	add(database.Book{AuthorID: &legacy, IsPrimaryVersion: &yes}, []int{co}, 2, 0)       // credits do not name AuthorID
	add(database.Book{AuthorID: &legacy, IsPrimaryVersion: &yes}, nil, 2, 0)             // no credits
	add(database.Book{AuthorID: &co, IsPrimaryVersion: &yes, Explicit: &yes}, nil, 1, 0) // explicit
	add(database.Book{AuthorID: &hidden, IsPrimaryVersion: &yes, HiddenFromOthers: true}, []int{hidden}, 1, 0)

	svc := NewAuthorSeriesService(ps)
	for _, memdb := range []bool{true, false} {
		ps.UseMemDB = memdb
		list, err := svc.ListAuthorsWithCounts()
		require.NoError(t, err)
		for _, aud := range []audience.Audience{audience.Everything, audience.Explicit, audience.Clean} {
			ex, err := ExcludedFrom(ps, aud)
			require.NoError(t, err)
			want := map[int]AuthorWithCount{}
			for _, a := range ex.NarrowAuthors(list).Items {
				want[a.ID] = a
			}
			for _, id := range []int{main, co, legacy, hidden, empty, 9999} {
				got, err := svc.AuthorWithCounts(id, aud)
				require.NoError(t, err)
				w, ok := want[id]
				if !ok {
					require.Nil(t, got, "memdb=%t aud=%v id=%d", memdb, aud, id)
					continue
				}
				require.NotNil(t, got, "memdb=%t aud=%v id=%d", memdb, aud, id)
				// Compared as the body clients read: the two alias reads differ in
				// the time zone pointer of an equal instant.
				wantJSON, err := json.Marshal(w)
				require.NoError(t, err)
				gotJSON, err := json.Marshal(got)
				require.NoError(t, err)
				require.JSONEq(t, string(wantJSON), string(gotJSON), "memdb=%t aud=%v id=%d", memdb, aud, id)
			}
			if aud == audience.Everything {
				require.Equal(t, 3, want[main].BookCount)
				require.Equal(t, 5, want[main].FileCount)
				require.Equal(t, 1, want[legacy].BookCount)
				require.Equal(t, 4, want[legacy].FileCount)
			}
		}
	}
}
