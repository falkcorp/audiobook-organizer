// file: internal/server/handlers/audiobooks/facets_narrow_internal_test.go
// guid: 501f1324-32d0-4748-8ad3-0922f14644f4

package audiobookshandler

import (
	"reflect"
	"testing"
)

func TestDropGoneKeepsValuesTheIndexNeverCounted(t *testing.T) {
	got := dropGone([]string{"Fantasy", "Erotica", "Unindexed"},
		map[string]int{"Fantasy": 2, "Erotica": 1}, map[string]int{"Fantasy": 2})
	if want := []string{"Fantasy", "Unindexed"}; !reflect.DeepEqual(got, want) {
		t.Errorf("dropGone = %v, want %v", got, want)
	}
}
