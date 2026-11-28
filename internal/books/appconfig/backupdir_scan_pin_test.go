// file: internal/books/appconfig/backupdir_scan_pin_test.go
// guid: 5d76b443-dd37-4525-b25a-e0b7ead5563e

package appconfig

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
)

// TestEngine_BackupDirProjectionKeepsADotlessBackupDirOutOfTheScan pins the
// chain that keeps a DOTLESS backup directory inside the library root from
// being scanned as a library folder, after the M6 settings migration moved the
// operator's backup_dir into the core store:
//
//	store row core.backup.dir -> rename row {head: "backup_dir", ClassKey}
//	(cutover/rename_data.go) -> Engine.Rebuild -> config.Project ->
//	config.AppConfig.BackupDir -> appdirs.Current (backup.ResolveDir) ->
//	scanner.ScanDirectoryParallel's pathutil.ShouldSkipDir.
//
// Nothing hand-sets BackupDir: the value is written only as the store row and
// travels through the real Engine, the production publish func (config.Project)
// and the real scanner walk. The seam is the real one because the Engine takes
// its core store through the Store interface, so the fakeAccess here stands in
// for core's store alone; every hop after it is production code.
//
// The control (a second dotless directory that is not the backup dir, holding
// the same kind of file) proves the skip is by path and not a property of the
// file: it must still be scanned.
func TestEngine_BackupDirProjectionKeepsADotlessBackupDirOutOfTheScan(t *testing.T) {
	saved := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(saved) })

	root := t.TempDir()
	backupDir := filepath.Join(root, "backups") // no dot: the dot rule cannot skip it
	shelfDir := filepath.Join(root, "shelf")    // the control
	for _, d := range []string{backupDir, shelfDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(dir, name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte("not real audio"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(backupDir, "Hush.m4b")
	write(shelfDir, "Year One.m4b")

	f := newFake()
	b, err := json.Marshal(backupDir)
	if err != nil {
		t.Fatal(err)
	}
	f.vals["core.backup.dir"] = b
	e := New(f, config.Project)
	if err := e.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	if got := config.Snapshot().BackupDir; got != backupDir {
		t.Errorf("cfg.BackupDir = %q after projecting core.backup.dir, want %q", got, backupDir)
	}

	// After Start: config.Project replaces the whole Config, so anything set
	// earlier is gone. This is the scan's own input, not the backup dir.
	config.SetForTest(func(c *config.Config) { c.SupportedExtensions = []string{".m4b"} })
	books, err := scanner.ScanDirectoryParallel(context.Background(), root, 2, nil)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	var inBackup, inShelf int
	for _, bk := range books {
		switch {
		case strings.HasPrefix(bk.FilePath, backupDir):
			inBackup++
		case strings.HasPrefix(bk.FilePath, shelfDir):
			inShelf++
		}
	}
	if inBackup != 0 {
		t.Errorf("the scan picked up %d book(s) from the dotless backup dir %s; it must be skipped by path", inBackup, backupDir)
	}
	if inShelf != 1 {
		t.Errorf("the control directory %s yielded %d book(s), want 1 (the skip must be by path, not by file)", shelfDir, inShelf)
	}
}
