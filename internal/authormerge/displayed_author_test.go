// file: internal/authormerge/displayed_author_test.go
// guid: 57bb2e2e-9f04-449b-a028-c8222089a156

package authormerge

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
)

// A book can display a name other than its primary author's. The undo row holds
// that copy as the repoint replaced it, also when it changed after the row was
// first written.
func TestMoveCredits_JournalsTheDisplayedAuthor(t *testing.T) {
	for _, atomic := range []bool{true, false} {
		for name, changed := range map[string]*database.Author{
			"as read":            nil,
			"changed in between": {ID: 1, Name: "Shown Later"},
		} {
			t.Run(name, func(t *testing.T) {
				f := newFake()
				shown := &database.Author{ID: 9, Name: "Shown Name"}
				before := []database.BookAuthor{{BookID: "b", AuthorID: 1, Role: "author"}}
				f.books["b"] = &database.Book{ID: "b", AuthorID: new(1), Author: shown}
				f.junction["b"] = before
				want := shown
				if changed != nil {
					want = changed
					f.afterRead = func(b *database.Book) { b.Author = changed }
				}
				var st CreditsStore = f
				if atomic {
					st = &creditsFake{fakeStore: f}
				}
				res, err := MoveCredits(st, "op", CreditMove{BookID: "b", FromID: 1, IntoID: 2, Into: &database.Author{ID: 2, Name: "Keep"},
					Before: before, After: []database.BookAuthor{{BookID: "b", AuthorID: 2, Role: "author"}}, PrimaryBefore: new(1)})
				require.NoError(t, err)
				require.True(t, res.PrimaryRepointed)

				row := f.only(t)
				var snap undo.TitleRelinkCreditsSnapshot
				require.NoError(t, json.Unmarshal([]byte(row.OldValue), &snap))
				require.True(t, snap.AuthorKnown)
				require.Equal(t, want, snap.Author)
				require.Equal(t, before, snap.Credits)
			})
		}
	}
}
