// file: cmd/offline_identity_umask_unix_test.go
// version: 0.1.0
// guid: c0e11ec0-46c1-4c58-892d-65d39277e2a1
// last-edited: 2026-11-29

//go:build !windows

package cmd

import (
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// withUmask sets the process umask for the rest of the test and puts the old
// one back at cleanup. The umask is process-wide, so a test that calls this
// must not run in parallel with any other (none here call t.Parallel).
func withUmask(t *testing.T, mask int) {
	t.Helper()
	old := syscall.Umask(mask)
	t.Cleanup(func() { syscall.Umask(old) })
}

// keepProcessUmask puts the process umask back at cleanup to what it is now,
// for a test that runs code which sets it (Execute's setUmask).
func keepProcessUmask(t *testing.T) {
	t.Helper()
	old := syscall.Umask(0)
	syscall.Umask(old)
	t.Cleanup(func() { syscall.Umask(old) })
}

// groupOrOtherWritable lists every directory under root that group or others
// can write, relative to root.
func groupOrOtherWritable(t *testing.T, root string) []string {
	t.Helper()
	var bad []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Mode().Perm()&0o022 != 0 {
			rel, _ := filepath.Rel(root, path)
			bad = append(bad, rel+" "+info.Mode().Perm().String())
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	return bad
}

// TestOfflineCommandsOnAFlippedStore_UnderAGroupWritableUmask runs the flipped
// store's offline paths under umask 0002, the one GitHub's runners use. Under
// 0022 (most build hosts) a directory made 0777-before-umask comes out 0755 and
// the swap lock's group-or-others-write check never sees it; under 0002 it comes
// out 0775 and every offline command refuses the state directory. The cell pins
// three things: the boot makes its state directory without group or others
// write whatever the umask; the clone the other cells use is that directory
// with its modes (copyTreeKeepingModes), not the umask's; and restore-offline
// makes its restore/<id> journal directories without group or others write.
func TestOfflineCommandsOnAFlippedStore_UnderAGroupWritableUmask(t *testing.T) {
	withUmask(t, 0o002)

	stateDir, dbPath := flippedStore(t)
	if bad := groupOrOtherWritable(t, stateDir); len(bad) != 0 {
		t.Fatalf("the boot made state directories group or others can write under umask 0002: %v", bad)
	}

	t.Run("clone keeps the modes", func(t *testing.T) {
		newState, newDB := cloneFlippedStore(t, stateDir, dbPath)
		src, err := os.Stat(stateDir)
		if err != nil {
			t.Fatal(err)
		}
		dst, err := os.Stat(newState)
		if err != nil {
			t.Fatal(err)
		}
		if src.Mode().Perm() != dst.Mode().Perm() {
			t.Errorf("clone state dir mode = %v, source %v", dst.Mode().Perm(), src.Mode().Perm())
		}
		out, err := offlineRun(t, newDB, "storage", "journal-queue", "list")
		if err != nil {
			t.Errorf("storage journal-queue list under umask 0002 = %v\n%s", err, out)
		}
	})

	t.Run("restore-offline journals", func(t *testing.T) {
		ev := restoreOfflineOnFlipped(t, stateDir, dbPath)
		if ev.err != nil {
			t.Fatalf("restore-offline under umask 0002 = %v\n%s", ev.err, ev.allLogs)
		}
		if bad := groupOrOtherWritable(t, ev.state); len(bad) != 0 {
			t.Errorf("restore-offline made directories group or others can write under umask 0002: %v", bad)
		}
		if _, err := os.Stat(filepath.Join(ev.state, "restore")); err != nil {
			t.Errorf("restore-offline left no restore directory to check: %v", err)
		}
	})
}
