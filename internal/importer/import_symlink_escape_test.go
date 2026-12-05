// file: internal/importer/import_symlink_escape_test.go
// version: 1.0.0
// guid: 2cd8fc51-8aa1-4687-9e11-6d664fd6b2c2
// last-edited: 2026-11-29

package importer

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/fileops"
)

// ImportFile reads and stores the file it is given, so a file under an import
// path that is really a link to a file outside the allow-list is refused
// before any book is created; a link that stays inside is imported as before.
func TestImportFile_RefusesLinkOutsideTheAllowList(t *testing.T) {
	withSupportedExt(t)
	dir, inside := stageFixture(t)
	outsideDir, outside := stageFixture(t)
	if fileops.IsAllowedPath(outside, []database.ImportPath{{Path: dir}}) {
		t.Skipf("TMPDIR %q is under a default allow-list prefix, so nothing is outside it", outsideDir)
	}

	escaping := filepath.Join(dir, "Batman Year One", "01.m4b")
	if err := os.MkdirAll(filepath.Dir(escaping), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, escaping); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	staying := filepath.Join(dir, "Batman Year Two.m4b")
	if err := os.Symlink(inside, staying); err != nil {
		t.Fatal(err)
	}

	var rows []*database.BookFile
	st := importStore(dir, &rows)
	created := 0
	create := st.CreateBookFunc
	st.CreateBookFunc = func(b *database.Book) (*database.Book, error) {
		created++
		return create(b)
	}
	is := NewImportService(st)

	if _, err := is.ImportFile(&ImportFileRequest{FilePath: escaping}); !errors.Is(err, fileops.ErrPathNotAllowed) {
		t.Fatalf("link to a file outside the allow-list: got %v, want ErrPathNotAllowed", err)
	}
	// This text is what POST /api/v1/import returns to the client.
	if _, err := is.ImportFile(&ImportFileRequest{FilePath: escaping}); err == nil ||
		strings.Contains(err.Error(), outside) || strings.Contains(err.Error(), outsideDir) {
		t.Fatalf("refusal text must not name where the link points: %v", err)
	}
	if created != 0 || len(rows) != 0 {
		t.Fatalf("a refused import must create nothing: %d books, %d rows", created, len(rows))
	}

	resp, err := is.ImportFile(&ImportFileRequest{FilePath: staying})
	if err != nil {
		t.Fatalf("link that stays inside the allow-list refused: %v", err)
	}
	if len(rows) != 1 || rows[0].FilePath != staying || rows[0].BookID != resp.ID {
		t.Fatalf("row must be stored under the path as given %q, got %+v", staying, rows)
	}
}
