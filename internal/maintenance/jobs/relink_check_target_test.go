// file: internal/maintenance/jobs/relink_check_target_test.go
// guid: 7389b7dc-284a-4919-a294-4c8144db970e

package jobs

import (
	"os"
	"path/filepath"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

func TestRmtCheckTarget(t *testing.T) {
	dir := t.TempDir()
	folder := filepath.Join(dir, "Album")
	file := filepath.Join(folder, "a.m4b")
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	one := []database.BookFile{{ID: "1", FilePath: "/lib/A/T/a.m4b"}}
	two := append([]database.BookFile{{ID: "2", FilePath: "/lib/A/T/b.m4b"}}, one...)
	outside := []database.BookFile{{ID: "3", FilePath: "/lib2/A/T/a.m4b"}}
	for _, tc := range []struct {
		name   string
		rows   []database.BookFile
		target string
		ok     bool
	}{
		{"one row, a file", one, file, true},
		{"one row, a folder", one, folder, false},
		{"two rows, one file", two, file, false},
		{"no rows, a folder", nil, folder, true},
		{"rows outside the library only, a folder", outside, folder, true},
		{"target gone", one, filepath.Join(dir, "gone.m4b"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := rmt_checkTarget(&recordingBookFileMutator{files: tc.rows}, "b1", tc.target, "/lib")
			if (err == nil) != tc.ok {
				t.Fatalf("ok = %v, want %v (err %v)", err == nil, tc.ok, err)
			}
		})
	}
}
