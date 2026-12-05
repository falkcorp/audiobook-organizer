// file: internal/config/dirwritable_unix.go
// version: 1.0.0
// guid: 5dcf715d-de0f-4d0f-ae3a-a9dbec734a67
// last-edited: 2026-11-28

//go:build unix

package config

import (
	"fmt"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// CheckDatabaseDirWritable reports whether the process may create entries in
// the directory that holds path (the store's parent): access(2) with
// W_OK|X_OK, which reports a read-only filesystem (EROFS), a mode or ownership
// denial (EACCES) and an ACL denial alike, and creates nothing. It is the
// check a process that is about to write runs (its one caller is the serve
// boot, internal/books/boot.go); Config.Validate does not run it, because a
// validator must not touch the filesystem and cannot know whether its caller
// will write (a read-only offline command on a read-only snapshot is valid).
// An empty path is not judged here: Validate's own rules report it.
func CheckDatabaseDirWritable(path string) error {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	parent := filepath.Dir(path)
	if err := unix.Access(parent, unix.W_OK|unix.X_OK); err != nil {
		return fmt.Errorf("database_path parent directory %q is not writable: %w", parent, err)
	}
	return nil
}
