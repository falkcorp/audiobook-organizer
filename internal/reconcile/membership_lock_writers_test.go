// file: internal/reconcile/membership_lock_writers_test.go
// guid: 7e2a6c91-4f3b-4d58-b0c7-1a9e5d8f2b36

package reconcile

import (
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/versionprimary"
	"github.com/falkcorp/audiobook-organizer/internal/versionprimary/vptest"
)

// AssignOrphanVGs moves an ungrouped book into a new group, so it waits for a
// holder of the no-group sentinel (a regroup apply relying on its target
// staying ungrouped).
func TestAssignOrphanVGs_WaitsForNoGroupSentinel(t *testing.T) {
	prevRoot := libroot.Dir()
	defer func() { config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(prevRoot) }) }()
	const libRoot = "/lib"
	config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(libRoot) })

	store := newFakeStore()
	const id = "orphan"
	path := libRoot + "/orphan.m4b"
	store.books = append(store.books, database.BookCore{ID: id, Title: id, FilePath: path})
	store.byID[id] = &database.Book{ID: id, Title: id, FilePath: path}

	vptest.RequireWaitsForHolder(t,
		func() func() { return versionprimary.LockGroup("") },
		func() error {
			res, err := AssignOrphanVGs(store, libRoot)
			if err == nil && res.Assigned != 1 {
				t.Errorf("Assigned=%d, want 1", res.Assigned)
			}
			return err
		},
		func() bool {
			b, err := store.GetBookByID(id)
			return err == nil && b != nil && (b.VersionGroupID == nil || *b.VersionGroupID == "")
		})
}
