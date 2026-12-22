// file: internal/batch/tag_changes_test.go
// guid: 813acf88-bea9-441a-bb1d-1e506913bf06

package batch

import (
	"slices"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// A bulk edit marks, and lists for the file write, the books whose tags it
// changed, and only those: b2 already holds the new publisher, and a rating or
// version note is in no tag.
func TestBatchEdits_MarkAndListTheBooksWhoseTagsChanged(t *testing.T) {
	for _, tc := range []struct {
		name    string
		updates map[string]any
		want    []string
	}{
		{"publisher", map[string]any{"publisher": "New House"}, []string{"b1"}},
		{"title", map[string]any{"title": "New"}, []string{"b1", "b2"}},
		{"version notes", map[string]any{"version_notes": "v2"}, nil},
	} {
		for _, endpoint := range []string{"update", "operations"} {
			t.Run(tc.name+"/"+endpoint, func(t *testing.T) {
				store := NewMockBookStore()
				store.books["b1"] = &database.Book{ID: "b1", Title: "One", Publisher: new("Old House")}
				store.books["b2"] = &database.Book{ID: "b2", Title: "Two", Publisher: new("New House")}
				bs := NewBatchService(store)
				var resp *BatchResponse
				if endpoint == "update" {
					resp = bs.UpdateAudiobooks(&BatchUpdateRequest{IDs: []string{"b1", "b2"}, Updates: tc.updates})
				} else {
					resp = bs.ExecuteOperations(&BatchOperationsRequest{Operations: []BatchOperationItem{
						{ID: "b1", Action: "update", Updates: tc.updates},
						{ID: "b2", Action: "update", Updates: tc.updates},
					}})
				}
				if resp.Success != 2 {
					t.Fatalf("resp = %+v", resp)
				}
				if !slices.Equal(resp.TagsChanged, tc.want) {
					t.Errorf("TagsChanged = %v, want %v", resp.TagsChanged, tc.want)
				}
				for id, b := range store.books {
					if marked := b.MetadataUpdatedAt != nil; marked != slices.Contains(tc.want, id) {
						t.Errorf("%s marked for the write-back = %v", id, marked)
					}
				}
			})
		}
	}
}
