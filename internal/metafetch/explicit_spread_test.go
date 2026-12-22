// file: internal/metafetch/explicit_spread_test.go
// guid: 4872a298-f08f-482c-b18a-22ce24eb307d

package metafetch

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// An apply that sets Audible's explicit flag gives it to the organized copy
// of the same work, and to nothing else in the group; the member write keeps
// updated_at.
func TestApplyMetadataCandidate_SpreadsExplicitToSameWorkCopy(t *testing.T) {
	g := "vg-1"
	asin := "B00TEST123"
	rows := map[string]*database.Book{
		"b1":    {ID: "b1", Title: "Night Work", ASIN: &asin, VersionGroupID: &g},
		"copy":  {ID: "copy", Title: "Night Work", VersionGroupID: &g},
		"other": {ID: "other", Title: "Day Work", VersionGroupID: &g},
	}
	var mu sync.Mutex
	var preserved []string
	mock := &database.MockStore{
		GetBookByIDFunc: func(id string) (*database.Book, error) {
			mu.Lock()
			defer mu.Unlock()
			b := *rows[id]
			return &b, nil
		},
		UpdateBookFunc: func(id string, b *database.Book) (*database.Book, error) {
			mu.Lock()
			defer mu.Unlock()
			c := *b
			rows[id] = &c
			return b, nil
		},
		GetBooksByVersionGroupFunc: func(string) ([]database.Book, error) {
			mu.Lock()
			defer mu.Unlock()
			var out []database.Book
			for _, b := range rows {
				out = append(out, *b)
			}
			return out, nil
		},
		ModifyBookPreservingUpdatedAtFunc: func(id string, fn func(*database.Book) error) (*database.Book, error) {
			mu.Lock()
			defer mu.Unlock()
			c := *rows[id]
			if err := fn(&c); err != nil {
				return nil, err
			}
			rows[id] = &c
			preserved = append(preserved, id)
			return &c, nil
		},
		CreateAuthorFunc: func(name string) (*database.Author, error) {
			return &database.Author{ID: 5, Name: name}, nil
		},
	}
	yes := true
	cand := MetadataCandidate{Title: "Night Work", ASIN: asin, Explicit: &yes, Source: "Audible"}
	_, err := NewService(mock).ApplyMetadataCandidate("b1", cand, []string{"title", "explicit"})
	require.NoError(t, err)

	require.True(t, *rows["b1"].Explicit)
	require.NotNil(t, rows["copy"].Explicit)
	require.True(t, *rows["copy"].Explicit)
	require.Nil(t, rows["other"].Explicit, "a different title is a different book")
	require.Equal(t, []string{"copy"}, preserved)
}
