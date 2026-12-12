// file: internal/libroot/libroot.go
// guid: e6d50810-60fa-4208-b353-6ea23aa2a7a7

// Package libroot is books' one accessor for the library root directory.
//
// Every production reader of the library root calls Dir. Until the F7-09
// flip, Dir answers the root_dir setting (config.LibraryRootDir, the same
// AppConfig value the readers used to read directly), so this package changes
// no behaviour. At the flip books installs the library's own root reader
// (roots.Reader.RootDir) with Install after library.New and Reload, and the
// config fallback goes with the root_dir field: the flip edits this package
// and one line in books, not the hundred-odd readers.
//
// libroot imports only the standard library and internal/config, so any
// package from the config layer up may read the root through it.
package libroot

import (
	"sync"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/config"
)

// source is the installed root reader, or nil for the config fallback. It is
// a plain package variable under mu, not an atomic.Pointer, so the jobs write
// oracle (internal/maintenance/jobs writes_oracle_test.go) can resolve the
// call through it to what Install stores there.
var (
	mu     sync.RWMutex
	source func() string
)

// Dir returns the library root directory, "" when none is configured. It is
// one uncontended read lock plus the source's own cost: callers may call it
// per use.
func Dir() string {
	mu.RLock()
	src := source
	mu.RUnlock()
	if src != nil {
		return src()
	}
	return config.LibraryRootDir()
}

// Install makes src the source Dir answers from and returns a func that puts
// the previous source back. A nil src restores the config fallback. Books
// calls it once at boot (the F7-09 flip); nothing calls it before then.
func Install(src func() string) (restore func()) {
	mu.Lock()
	prev := source
	source = src
	mu.Unlock()
	return func() {
		mu.Lock()
		source = prev
		mu.Unlock()
	}
}

// SetForTest makes Dir answer dir for the rest of t, then restores the
// previous source. It overrides Dir only: code that still reads root_dir from
// config does not see it, so a test whose code under test does sets the
// config too (config.SetForTest). Like config.SetForTest it is process-wide,
// so a test that calls it must not run in parallel with another that reads
// the root. It panics outside a test binary.
func SetForTest(t testing.TB, dir string) {
	t.Helper()
	if !testing.Testing() {
		panic("libroot.SetForTest called outside a test binary")
	}
	restore := Install(func() string { return dir })
	t.Cleanup(restore)
}
