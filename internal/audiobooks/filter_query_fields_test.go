// file: internal/audiobooks/filter_query_fields_test.go
// guid: b6dd3fc7-85d5-4a8e-9bac-8c7587a5bcda

package audiobooks

import (
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/search"
)

// The parser reads name: as a field term only for names it knows. A filter field
// it does not know would silently become free text.
func TestEveryFilterFieldIsAQueryField(t *testing.T) {
	for _, f := range KnownFilterFields() {
		if !search.IsQueryField(f) {
			t.Errorf("filter field %q is not in search.IsQueryField", f)
		}
	}
}
