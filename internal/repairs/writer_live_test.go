// file: internal/repairs/writer_live_test.go
// guid: 7d89f22e-f560-4b80-8dc7-b5abfdfd7626

package repairs

import (
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

func TestWriterModifyLive_RefusesRetiredBooks(t *testing.T) {
	yes, into := true, "b2"
	for name, retire := range map[string]func(*database.Book){
		"trashed": func(b *database.Book) { b.MarkedForDeletion = &yes },
		"merged":  func(b *database.Book) { b.MergedIntoBookID = &into },
	} {
		t.Run(name, func(t *testing.T) {
			s := newMemStore()
			seed(s)
			_, err := s.ModifyBook("b1", func(b *database.Book) error { retire(b); return nil })
			require.NoError(t, err)
			was := s.title("b1")
			w := NewWriter(s, s, "trim-titles", "bulk_update", "rp-")

			_, err = w.ModifyLive("b1", func(*database.Book) error { t.Error("fn ran on a retired book"); return nil })
			require.ErrorIs(t, err, ErrChangedSincePlan)
			require.Equal(t, was, s.title("b1"))

			_, err = w.ModifyLive("b2", func(b *database.Book) error { b.Title = "Set"; return nil })
			require.NoError(t, err)
			require.Equal(t, "Set", s.title("b2"))
		})
	}
}
