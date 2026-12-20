// file: internal/reconcile/retired_callers_test.go
// guid: 3a9f6c52-d018-4e47-b2c9-7e15a8d40f36

package reconcile

import (
	"os"
	"path/filepath"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// retiredHolderStore is the fake reconcile store plus the retired-row reader a
// production store has: GetBookFiles (inherited) skips retired rows, and
// GetBookFilesIncludingRetired returns them with the live ones.
type retiredHolderStore struct {
	*fakeReconcileStore
	retired map[string][]database.BookFile
}

func (s *retiredHolderStore) GetBookFilesIncludingRetired(bookID string) ([]database.BookFile, error) {
	live, _ := s.fakeReconcileStore.GetBookFiles(bookID)
	return append(append([]database.BookFile{}, live...), s.retired[bookID]...), nil
}

func (s *retiredHolderStore) GetRetiredBookFiles(holderID string) ([]database.BookFile, error) {
	return s.retired[holderID], nil
}

func (s *retiredHolderStore) GetAllBookFilesCoreIncludingRetired() ([]database.BookFileCore, error) {
	return nil, nil
}

func (s *retiredHolderStore) GetRetiredVersionsFromBook(string) ([]database.BookVersion, error) {
	return nil, nil
}

func (s *retiredHolderStore) GetBookFileByPIDIncludingRetired(string) (*database.BookFile, error) {
	return nil, nil
}

func (s *retiredHolderStore) GetBookFileByPathIncludingRetired(string) (*database.BookFile, error) {
	return nil, nil
}

var _ database.RetiredBookFileReader = (*retiredHolderStore)(nil)

// A duplicate library copy that holds ONLY retired rows reads as having no
// files through GetBookFiles. Without the include-retired read it would lose
// its file to os.Remove and then be refused by DeleteBook; it is kept, and
// counted as holding retired versions, in a dry run too.
func TestCleanupDuplicateVersionGroups_DuplicateHoldingOnlyRetiredRowsIsKept(t *testing.T) {
	for _, dry := range []bool{true, false} {
		root := t.TempDir()
		dupFile := filepath.Join(root, "b.m4b")
		if err := os.WriteFile(dupFile, []byte("audio"), 0o644); err != nil {
			t.Fatal(err)
		}
		base := newFakeStore()
		vg := "vg-1"
		addCore(base, database.BookCore{ID: "01", Title: "Contagion", FilePath: filepath.Join(root, "a.m4b"), VersionGroupID: &vg})
		addCore(base, database.BookCore{ID: "02", Title: "Contagion", FilePath: dupFile, VersionGroupID: &vg})
		addCore(base, database.BookCore{ID: "03", Title: "Contagion", FilePath: "/src/a.m4b", VersionGroupID: &vg})
		s := &retiredHolderStore{fakeReconcileStore: base, retired: map[string][]database.BookFile{
			"02": {{ID: "r1", BookID: "02", FilePath: "/lib/old/shell.m4b", Retired: true, VersionID: "v1"}},
		}}

		res, err := CleanupDuplicateVersionGroups(s, root, dry)
		if err != nil {
			t.Fatal(err)
		}
		if res.DuplicatesRemoved != 0 || res.FilesDeleted != 0 || res.SkippedOwnsFiles != 1 || res.SkippedHoldsRetired != 1 {
			t.Errorf("dry=%v: result = %+v, want DuplicatesRemoved=0 FilesDeleted=0 SkippedOwnsFiles=1 SkippedHoldsRetired=1", dry, res)
		}
		if _, err := os.Stat(dupFile); err != nil {
			t.Errorf("dry=%v: the holder's file was removed from disk: %v", dry, err)
		}
		if _, ok := base.byID["02"]; !ok {
			t.Errorf("dry=%v: the duplicate holding retired rows was deleted", dry)
		}
	}
}
