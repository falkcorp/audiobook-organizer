// file: internal/server/handlers/audiobooks/handler_files_relocate_folder_symlink_test.go
// guid: 3f8f4f0e-1d0b-4d3e-8c58-5a2b0b7a9e14

package audiobookshandler_test

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/fileops"
	audiobookshandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/audiobooks"
	audiobooksmocks "github.com/falkcorp/audiobook-organizer/internal/server/handlers/audiobooks/mocks"
	"github.com/stretchr/testify/mock"
)

// relocateStore advertises the GetAllImportPaths that relocate reads through a
// type assertion on its (narrow) store.
type relocateStore struct {
	audiobookshandler.AudiobooksStore
	paths []roots.ImportRoot
}

func (s relocateStore) GetAllImportPaths() ([]roots.ImportRoot, error) { return s.paths, nil }

// Folder mode checks the folder and then each file it matches: a link in the
// folder that leaves the allow-list is reported and not saved as the file's
// path, while a plain file beside it is relocated.
func TestRelocateBookFiles_FolderModeSkipsAMatchThatIsALinkOut(t *testing.T) {
	lib, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	outside, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ips := []roots.ImportRoot{{Path: lib}}
	if fileops.IsAllowedPath(outside, ips) {
		t.Skipf("TMPDIR %q is under a default allow-list prefix, so nothing is outside it", outside)
	}
	folder := filepath.Join(lib, "Batman Year One")
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	good := filepath.Join(folder, "01.mp3")
	if err := os.WriteFile(good, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(outside, "Joker Origin.mp3")
	if err := os.WriteFile(secret, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(folder, "02.mp3")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	h, d := newHandlerWithStore(t, func(m *audiobooksmocks.MockAudiobooksStore) audiobookshandler.AudiobooksStore {
		return relocateStore{AudiobooksStore: m, paths: ips}
	})
	d.store.EXPECT().GetBookByID("b1").Return(&database.Book{ID: "b1"}, nil)
	d.store.EXPECT().GetBookFiles("b1").Return([]database.BookFile{
		{ID: "f1", BookID: "b1", FilePath: "/old/01.mp3"},
		{ID: "f2", BookID: "b1", FilePath: "/old/02.mp3"},
	}, nil)
	// Only the plain file is saved; a call for f2 fails the mock.
	d.store.EXPECT().UpdateBookFile("f1", mock.MatchedBy(func(f *database.BookFile) bool {
		return f.FilePath == good
	})).Return(nil)
	d.store.EXPECT().ModifyBook("b1", mock.Anything).Return(&database.Book{ID: "b1"}, nil)

	c, w := newCtx("POST", "/audiobooks/b1/relocate", map[string]any{"folder_path": folder}, p("id", "b1"))
	h.RelocateBookFiles(c)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, `"updated":1`) {
		t.Errorf("want one file updated, got %s", body)
	}
	if !strings.Contains(body, "02.mp3 is not in an allowed directory") {
		t.Errorf("the skipped file is not reported with a reason: %s", body)
	}
	if strings.Contains(body, secret) || strings.Contains(body, outside) {
		t.Errorf("the response names where the link points: %s", body)
	}
}
