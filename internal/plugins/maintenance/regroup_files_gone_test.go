// file: internal/plugins/maintenance/regroup_files_gone_test.go
// guid: 73f4cc32-ae82-45d7-8b4f-9a2491156f33

package maintenance

import (
	"os"
	"path/filepath"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

func TestShatterBookOf_NoFile(t *testing.T) {
	there := filepath.Join(t.TempDir(), "a.m4b")
	if err := os.WriteFile(there, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	gone := there + ".gone"
	for name, tc := range map[string]struct {
		files []database.BookFile
		want  bool
	}{
		"no rows":                      {nil, true},
		"row not marked":               {[]database.BookFile{{FilePath: gone}}, false},
		"marked and gone":              {[]database.BookFile{{FilePath: gone, Missing: true}}, true},
		"marked but the file is there": {[]database.BookFile{{FilePath: there, Missing: true}}, false},
	} {
		if got := shatterBookOf(&database.Book{ID: "b"}, tc.files).NoFile; got != tc.want {
			t.Errorf("%s: NoFile = %v, want %v", name, got, tc.want)
		}
	}
}
