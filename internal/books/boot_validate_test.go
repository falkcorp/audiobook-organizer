// file: internal/books/boot_validate_test.go
// version: 1.0.0
// guid: 7dbdbad3-cba4-4f24-80ee-4228f806e328
// last-edited: 2026-11-28

package books

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/config"
)

// TestValidateServeConfig_RefusesAnUnwritableStoreParent: the serve boot's
// "config.Validate" step stays fatal on a store whose parent directory it may
// not write, now that Config.Validate no longer probes it (a read-only
// offline command must pass on a read-only store), and it creates nothing
// finding out.
func TestValidateServeConfig_RefusesAnUnwritableStoreParent(t *testing.T) {
	restoreConfigForTest(t)
	dir := t.TempDir()
	config.SetForTest(func(c *config.Config) {
		c.DatabasePath = filepath.Join(dir, "batcave.pebble")
		c.PlaylistDir = filepath.Join(dir, "playlists")
		c.DatabaseType = "pebble"
	})
	if err := validateServeConfig(); err != nil {
		t.Fatalf("a writable store parent: %v", err)
	}
	if os.Geteuid() == 0 {
		t.Skip("root passes every mode check: the 0500 case needs an unprivileged user")
	}
	ro := filepath.Join(dir, "arkham")
	if err := os.Mkdir(ro, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ro, 0o700) })
	config.SetForTest(func(c *config.Config) { c.DatabasePath = filepath.Join(ro, "batcave.pebble") })
	err := validateServeConfig()
	want := fmt.Sprintf("database_path parent directory %q is not writable", ro)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("validateServeConfig on a 0500 store parent = %v, want it to name %s", err, want)
	}
	if entries, rerr := os.ReadDir(ro); rerr != nil || len(entries) != 0 {
		t.Errorf("the check left entries in the parent it judged: %v %v", entries, rerr)
	}
}
