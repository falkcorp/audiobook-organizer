// file: internal/config/dirwritable_other.go
// version: 1.0.0
// guid: 7961990e-5f76-41e6-a74e-03c610baeb7d
// last-edited: 2026-11-28

//go:build !unix

package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// CheckDatabaseDirWritable off unix has no access(2): it stats the store's
// parent and reads the owner-write bit of its mode. That is weaker than the
// unix check (it sees neither an ACL nor a read-only mount, and on Windows the
// bit is only the read-only attribute), and like it, it creates nothing. See
// dirwritable_unix.go for where it runs and why Validate does not.
func CheckDatabaseDirWritable(path string) error {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	parent := filepath.Dir(path)
	fi, err := os.Stat(parent)
	if err != nil {
		return fmt.Errorf("database_path parent directory %q is not writable: %w", parent, err)
	}
	if !fi.IsDir() || fi.Mode().Perm()&0o200 == 0 {
		return fmt.Errorf("database_path parent directory %q is not writable", parent)
	}
	return nil
}
