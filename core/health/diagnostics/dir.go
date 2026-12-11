// file: core/health/diagnostics/dir.go
// version: 1.0.0
// guid: 20e8722b-9c47-443c-8320-ba3326aa54cd
// last-edited: 2026-12-09

package diagnostics

import (
	"errors"
	"fmt"
	"os"
	"sync"
)

// Dir is core.diagnostics.dir, the directory every bundle lives in, as an
// os.Root opened on first use rather than at boot. A boot writes nothing past
// its boot filesystem (COR10-7), and a boot that never exports never creates
// the directory: the exporter creates it (0700) when a run writes its first
// bundle, and the download and the prune read it only if it is there.
//
// Once opened the root is kept until Close. A failed open is not kept: the
// next use tries again, so an operator who fixes the directory's permissions
// need not restart.
type Dir struct {
	path   string
	mu     sync.Mutex
	root   *os.Root
	closed bool
}

// NewDir is the directory at path (absolute or relative to the process's
// working directory). It touches nothing on disk.
func NewDir(path string) *Dir { return &Dir{path: path} }

// DirOf is a Dir over a root the caller already opened; Close closes it.
func DirOf(root *os.Root) *Dir { return &Dir{path: root.Name(), root: root} }

// errDirClosed is a use after Close.
func errDirClosed() error { return errors.New("diagnostics: the bundle directory is closed") }

// Create is the root, creating the directory (0700, with its parents) first
// when it is absent. The exporter's call.
func (d *Dir) Create() (*os.Root, error) { return d.open(true) }

// Open is the root of the directory as it is: an absent directory is an
// error that matches fs.ErrNotExist, and nothing is created. The download's
// and the prune's call.
func (d *Dir) Open() (*os.Root, error) { return d.open(false) }

func (d *Dir) open(create bool) (*os.Root, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil, errDirClosed()
	}
	if d.root != nil {
		return d.root, nil
	}
	if create {
		if err := os.MkdirAll(d.path, 0o700); err != nil {
			return nil, fmt.Errorf("diagnostics: create %s: %w", d.path, err)
		}
	}
	root, err := os.OpenRoot(d.path)
	if err != nil {
		return nil, fmt.Errorf("diagnostics: open %s: %w", d.path, err)
	}
	d.root = root
	return root, nil
}

// Close releases the root, if one was opened; later uses fail. A nil Dir and a
// second Close are no-ops.
func (d *Dir) Close() error {
	if d == nil {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.closed = true
	if d.root == nil {
		return nil
	}
	err := d.root.Close()
	d.root = nil
	return err
}
