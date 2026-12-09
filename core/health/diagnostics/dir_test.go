// file: core/health/diagnostics/dir_test.go
// version: 1.0.0
// guid: 0c7e2b8f-5d1a-4f63-9a0e-3b6d8c2f71a4
// last-edited: 2026-12-09

package diagnostics_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/health/diagnostics"
)

// TestDir_OpenedOnFirstUse: NewDir touches nothing; Open of an absent
// directory is fs.ErrNotExist and creates nothing; Create makes it 0700 and
// both then return the same root; after Close every use fails.
func TestDir_OpenedOnFirstUse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "diagnostics")
	d := diagnostics.NewDir(path)
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("NewDir touched %s: %v", path, err)
	}
	if _, err := d.Open(); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Open of an absent directory = %v, want fs.ErrNotExist", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Open created %s: %v", path, err)
	}
	created, err := d.Create()
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	fi, err := os.Stat(path)
	if err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
		t.Fatalf("Create left %s as %v, %v; want a 0700 directory", path, fi, err)
	}
	opened, err := d.Open()
	if err != nil || opened != created {
		t.Fatalf("Open after Create = %p, %v; want the created root %p", opened, err, created)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := d.Create(); err == nil {
		t.Error("Create after Close succeeded")
	}
	if err := d.Close(); err != nil {
		t.Errorf("a second Close: %v", err)
	}
	var none *diagnostics.Dir
	if err := none.Close(); err != nil {
		t.Errorf("a nil Dir's Close: %v", err)
	}
}

// TestPruneTask_NoDirectoryYet: a prune before any export removes nothing,
// succeeds, and does not create the directory.
func TestPruneTask_NoDirectoryYet(t *testing.T) {
	path := filepath.Join(t.TempDir(), "diagnostics")
	def := diagnostics.PruneTask(diagnostics.NewDir(path), func() time.Duration { return time.Hour }, func() time.Time { return fixedNow })
	if res := runPruneTask(t, def); res.Removed != 0 || res.Retention != "1h0m0s" {
		t.Errorf("result = %+v, want nothing removed at 1h", res)
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the prune created %s: %v", path, err)
	}
}
