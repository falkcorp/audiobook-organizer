// file: internal/server/handlers/versions_split_audience_test.go
// guid: 1d96fc55-d688-49f7-b463-7d305d55b016

package handlers_test

import (
	"net/http"
	"slices"
	"testing"

	"github.com/gin-gonic/gin"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
)

// A book split off a hidden one holds that book's audio: it stays hidden,
// explicit and shared as the source is.
func TestSplits_NewBookKeepsWhoMaySeeTheSource(t *testing.T) {
	for name, split := range map[string]func(*handlers.VersionsHandler, *gin.Context){
		"version":     (*handlers.VersionsHandler).SplitVersion,
		"to books":    (*handlers.VersionsHandler).SplitSegmentsToBooks,
		"to one book": (*handlers.VersionsHandler).SplitSegmentsToBooks,
	} {
		t.Run(name, func(t *testing.T) {
			store := openSplitStore(t)
			src, ids := seedSplitBook(t, store, "/lib/Arkham", "/lib/Arkham/a/01 - Hush.mp3", "/lib/Arkham/b/02 - Silence.mp3")
			yes := true
			if _, err := store.ModifyBook(src.ID, func(b *database.Book) error {
				b.HiddenFromOthers, b.SharedWith = true, []string{"u1"}
				b.Explicit, b.ExplicitSetBy = &yes, database.ExplicitSetByOwner
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			body := `{"segment_ids":["` + ids[0] + `"]}`
			if name == "to one book" {
				body = `{"as_one_book":true,"segment_ids":["` + ids[0] + `"]}`
			}
			c, _, res := versionsCall(src.ID, body)
			split(handlers.NewVersionsHandler(store), c)
			if code, body := res(); code != http.StatusOK {
				t.Fatalf("want 200, got %d: %s", code, body)
			}
			row, err := store.GetBookFileByPath("/lib/Arkham/a/01 - Hush.mp3")
			if err != nil || row == nil || row.BookID == src.ID {
				t.Fatalf("the file did not move off the source: %+v %v", row, err)
			}
			b := mustGetBook(t, store, row.BookID)
			if !b.HiddenFromOthers || b.Explicit == nil || !*b.Explicit ||
				b.ExplicitSetBy != database.ExplicitSetByOwner || !slices.Equal(b.SharedWith, []string{"u1"}) {
				t.Fatalf("the split-off book lost the source's visibility: %+v", b)
			}
		})
	}
}
