// file: internal/organizer/first_placement.go
// guid: 48d14428-0947-4361-bd7d-0bcaf12be3df

package organizer

import (
	"fmt"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// AwaitsFirstPlacement reports whether b still waits to be brought into the
// library: a visible book that was never organized. A hidden version was put
// aside by an organize, a merge or a person, and a book in state organized or
// organized_source has had its library copy; when that copy is gone, somebody
// removed it.
func AwaitsFirstPlacement(b *database.Book) bool {
	if database.IsInTrash(b) || !database.EffectiveIsPrimaryVersion(b.IsPrimaryVersion) {
		return false
	}
	return b.LibraryState == nil || (*b.LibraryState != "organized" && *b.LibraryState != "organized_source")
}

// trashLister is the one read trashedGroups needs. It is not part of Store,
// which every organize caller implements.
type trashLister interface {
	ListSoftDeletedBooks(limit, offset int, olderThan *time.Time) ([]database.Book, error)
}

// trashedGroups answers whether a version group has a member in the trash. It
// reads the trash once, on the first question: few runs ask at all.
type trashedGroups struct {
	db     Store
	groups map[string]bool
	err    error
}

func (t *trashedGroups) has(group string) (bool, error) {
	if t.groups == nil && t.err == nil {
		lister, ok := database.AsCapability[trashLister](t.db)
		if !ok {
			t.err = fmt.Errorf("this store cannot list the trash")
			return false, t.err
		}
		trashed, err := lister.ListSoftDeletedBooks(0, 0, nil)
		if err != nil {
			t.err = err
			return false, err
		}
		t.groups = make(map[string]bool, len(trashed))
		for i := range trashed {
			if g := trashed[i].VersionGroupID; g != nil && *g != "" {
				t.groups[*g] = true
			}
		}
	}
	return t.groups[group], t.err
}
