// file: internal/scanner/service_test.go
// guid: b2c3d4e5-f6a7-b8c9-d0e1-f2a3b4c5d6e7

package scanner

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

func TestScanService_DetermineFoldersToScan_SpecificFolder(t *testing.T) {
	mockDB := &database.MockStore{}
	ss := NewScanService(mockDB)

	testLog := logger.New("test")
	folderPath := "/test/folder"
	req := &ScanRequest{FolderPath: &folderPath}

	folders, err := ss.determineFoldersToScan(req.FolderPath, false, false, testLog)

	if err != nil {
		t.Errorf("expected no error, got %v", err)
	}
	if len(folders) != 1 || folders[0] != "/test/folder" {
		t.Errorf("expected ['/test/folder'], got %v", folders)
	}
}

func TestScanService_DetermineFoldersToScan_AllImportPaths(t *testing.T) {
	roots.SeedForTest(t, []roots.ImportRoot{
		{Path: "/import/path1", Enabled: true},
		{Path: "/import/path2", Enabled: false},
		{Path: "/import/path3", Enabled: true},
	}...)
	mockDB := &database.MockStore{}
	ss := NewScanService(mockDB)

	testLog := logger.New("test")
	folders, err := ss.determineFoldersToScan(nil, false, false, testLog)

	if err != nil {
		t.Errorf("expected no error, got %v", err)
	}
	// Should include only enabled import paths
	if len(folders) != 2 {
		t.Errorf("expected 2 folders, got %d", len(folders))
	}
}

func TestScanService_PerformScan_NoFolders(t *testing.T) {
	roots.InstallForTest(t)
	mockDB := &database.MockStore{}
	ss := NewScanService(mockDB)

	ctx := context.Background()
	testLog := logger.New("test")
	req := &ScanRequest{}

	err := ss.PerformScan(ctx, req, testLog)

	if err != nil {
		t.Errorf("expected no error for empty folders, got %v", err)
	}
}

type missingWarnings struct {
	logger.Logger
	count int
}

func (w *missingWarnings) Warn(string, ...any) { w.count++ }
func TestMissingRootWarningResetsAfterRecovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "import")
	s := new(ScanService)
	w := new(missingWarnings)
	for range 50 {
		if !s.missingRoot(path, scanRootOrigin{}, w) {
			t.Fatal("missing root reported available")
		}
	}
	if w.count != 1 {
		t.Fatal(w.count)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if s.missingRoot(path, scanRootOrigin{}, w) {
		t.Fatal("restored root reported missing")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if !s.missingRoot(path, scanRootOrigin{}, w) || w.count != 2 {
		t.Fatal("new outage not reported")
	}
}

func TestMissingRootSource(t *testing.T) {
	path := "/import"
	roots := []string{path}
	for _, tc := range []struct {
		origin     scanRootOrigin
		path, want string
	}{
		{rootOrigin(roots, nil, false), "/import/", "configured"},
		{rootOrigin(roots, &path, false), path, "explicit"},
		{rootOrigin(roots, nil, true), path, "pending"},
		{rootOrigin(roots, nil, false), "/import/book", "dirty"},
	} {
		if got := tc.origin.source(tc.path); got != tc.want {
			t.Errorf("got %q, want %q", got, tc.want)
		}
	}
}
