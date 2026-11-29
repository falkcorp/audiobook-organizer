// file: internal/config/dirwritable_test.go
// version: 1.0.0
// guid: 0b97f36d-3b74-4ba3-818b-b6318d6cfe55
// last-edited: 2026-11-28

package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestCheckDatabaseDirWritable: the check the serve boot runs. A writable
// parent passes, a missing one and a 0500 one are refused with the field's
// name, and an empty path is left to Validate. (It was Validate's
// validateParentDirWritable, which created a file to find out.)
func TestCheckDatabaseDirWritable(t *testing.T) {
	for _, p := range []string{"", "   "} {
		if err := CheckDatabaseDirWritable(p); err != nil {
			t.Errorf("CheckDatabaseDirWritable(%q) = %v, want nil (Validate judges an empty path)", p, err)
		}
	}
	dir := t.TempDir()
	if err := CheckDatabaseDirWritable(filepath.Join(dir, "batcave.pebble")); err != nil {
		t.Errorf("writable parent: %v", err)
	}
	err := CheckDatabaseDirWritable(filepath.Join(dir, "no-such-dir", "batcave.pebble"))
	if err == nil || !strings.Contains(err.Error(), "database_path parent directory") || !strings.Contains(err.Error(), "is not writable") {
		t.Errorf("missing parent: %v", err)
	}
	if os.Geteuid() == 0 {
		t.Skip("root passes every mode check: the 0500 case needs an unprivileged user")
	}
	ro := filepath.Join(dir, "arkham")
	if err := os.Mkdir(ro, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ro, 0o700) })
	before := dirSnapshot(t, ro)
	err = CheckDatabaseDirWritable(filepath.Join(ro, "batcave.pebble"))
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("database_path parent directory %q is not writable", ro)) {
		t.Errorf("0500 parent: %v", err)
	}
	if got := dirSnapshot(t, ro); got != before {
		t.Errorf("the check changed the directory it judged:\nbefore: %s\nafter:  %s", before, got)
	}
}

// TestProblemsWritesNothing: Problems (and so Validate, and every caller of
// NormalizeAndValidate, the offline commands' initConfig among them) creates
// nothing beside the store. Rehearsal saw the read-only cutover-blockers list
// modify the prod copy's dataset root: Problems created and removed a probe
// file in the database path's parent. The parent's entries and modification
// time are compared around the call; the time moves even for a file created
// and removed again.
func TestProblemsWritesNothing(t *testing.T) {
	dir := t.TempDir()
	c := Config{DatabasePath: filepath.Join(dir, "batcave.pebble"), PlaylistDir: filepath.Join(dir, "playlists")}
	before := dirSnapshot(t, dir)
	// A coarse filesystem clock would hide a probe made within its tick.
	time.Sleep(20 * time.Millisecond)
	_ = c.Problems()
	if err := c.Validate(); err != nil {
		t.Logf("Validate (its verdict is not this cell's question): %v", err)
	}
	if got := dirSnapshot(t, dir); got != before {
		t.Errorf("Problems/Validate changed the store's parent directory:\nbefore: %s\nafter:  %s", before, got)
	}
}

// dirSnapshot is a directory's sorted entry names and its modification time.
func dirSnapshot(t *testing.T, dir string) string {
	t.Helper()
	fi, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return fmt.Sprintf("mtime=%s entries=%v", fi.ModTime().Format(time.RFC3339Nano), names)
}
