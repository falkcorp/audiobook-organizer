// file: internal/libroot/libroot.go
// guid: e6d50810-60fa-4208-b353-6ea23aa2a7a7

// Package libroot is books' one accessor for the library's class-i inputs:
// the library root directory, the static protected paths and the path
// mappings (F7-09: root_dir, protected_paths, deluge_path_mappings and
// itunes.path_mappings left config.Config at the flip).
//
// Books installs the library's own readers (roots.Reader.RootDir and the
// Scope's mappings, the core.library.protected_paths entry) in Register after
// library.New and Reload. Before that, and in a process that never boots books
// (a bare unit test), Dir answers "" and the lists are empty: there is no
// settings fallback, because the settings no longer carry these keys.
//
// libroot imports only the standard library, so any package may read the
// root through it (internal/config included).
package libroot

import (
	"sync"
	"testing"
)

// PathMap maps a path prefix as a remote side reports it (Deluge, an iTunes
// library) to the absolute directory this host sees the same bytes under.
type PathMap struct {
	From string // prefix as the remote side writes it
	To   string // the same directory on this host
}

// Mapping sources, as core.library.mappings names them.
const (
	SourceDeluge = "download:deluge"
	SourceITunes = "itunes"
)

// source is the installed root reader, or nil. It is a plain package variable
// under mu, not an atomic.Pointer, so the jobs write oracle
// (internal/maintenance/jobs writes_oracle_test.go) can resolve the call
// through it to what Install stores there.
var (
	mu        sync.RWMutex
	source    func() string
	protected func() []string
	mappings  func(source string) []PathMap
)

// Dir returns the library root directory, "" when none is installed. It is
// one uncontended read lock plus the source's own cost: callers may call it
// per use.
func Dir() string {
	mu.RLock()
	src := source
	mu.RUnlock()
	if src != nil {
		return src()
	}
	return ""
}

// Install sets the library root reader and returns a func that puts the
// previous one back. Books calls it once per boot; nil uninstalls.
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

// ProtectedPaths returns the static protected path prefixes
// (core.library.protected_paths) and whether a source is installed. A caller
// whose check needs the list to be known (a validation that would refuse
// without it) skips the check when installed is false.
func ProtectedPaths() (paths []string, installed bool) {
	mu.RLock()
	src := protected
	mu.RUnlock()
	if src == nil {
		return nil, false
	}
	return src(), true
}

// InstallProtectedPaths sets the protected-paths reader; see Install.
func InstallProtectedPaths(src func() []string) (restore func()) {
	mu.Lock()
	prev := protected
	protected = src
	mu.Unlock()
	return func() {
		mu.Lock()
		protected = prev
		mu.Unlock()
	}
}

// Mappings returns the path mappings of one source (SourceDeluge,
// SourceITunes), nil when none are configured or nothing is installed.
func Mappings(src string) []PathMap {
	mu.RLock()
	fn := mappings
	mu.RUnlock()
	if fn == nil {
		return nil
	}
	return fn(src)
}

// InstallMappings sets the path-mapping reader; see Install.
func InstallMappings(fn func(source string) []PathMap) (restore func()) {
	mu.Lock()
	prev := mappings
	mappings = fn
	mu.Unlock()
	return func() {
		mu.Lock()
		mappings = prev
		mu.Unlock()
	}
}

// SetForTest installs dir as the library root for the rest of the test and
// puts the previous reader back on cleanup. Tests that share the process
// default must not run in parallel with each other.
func SetForTest(t testing.TB, dir string) {
	t.Helper()
	if !testing.Testing() {
		panic("libroot.SetForTest called outside a test binary")
	}
	settleBaselineForTest("libroot.dir")
	restore := Install(func() string { return dir })
	t.Cleanup(restore)
}

// SetProtectedPathsForTest installs paths as the protected-path list for the
// rest of the test.
func SetProtectedPathsForTest(t testing.TB, paths ...string) {
	t.Helper()
	if !testing.Testing() {
		panic("libroot.SetProtectedPathsForTest called outside a test binary")
	}
	settleBaselineForTest("libroot.protected")
	cp := append([]string(nil), paths...)
	t.Cleanup(InstallProtectedPaths(func() []string { return cp }))
}

// SetMappingsForTest installs maps as the mappings of source for the rest of
// the test (other sources answer nil).
func SetMappingsForTest(t testing.TB, source string, maps ...PathMap) {
	t.Helper()
	if !testing.Testing() {
		panic("libroot.SetMappingsForTest called outside a test binary")
	}
	settleBaselineForTest("libroot.mappings")
	cp := append([]PathMap(nil), maps...)
	t.Cleanup(InstallMappings(func(s string) []PathMap {
		if s == source {
			return cp
		}
		return nil
	}))
}

// ProtectedPathList is ProtectedPaths without the installed flag: the list,
// empty when nothing is installed.
func ProtectedPathList() []string {
	p, _ := ProtectedPaths()
	return p
}

// SetDirForTest installs dir as the library root with no cleanup: the global
// form of SetForTest for a test that saves and restores the root itself (the
// idiom the tests used with the root_dir setting). Test binaries only.
func SetDirForTest(dir string) {
	if !testing.Testing() {
		panic("libroot.SetDirForTest called outside a test binary")
	}
	TakeBaselineForTest("libroot.dir", Install(func() string { return dir }))
}

// SetProtectedPathListForTest installs paths as the protected-path list with
// no cleanup; see SetDirForTest. Test binaries only.
func SetProtectedPathListForTest(paths []string) {
	if !testing.Testing() {
		panic("libroot.SetProtectedPathListForTest called outside a test binary")
	}
	cp := append([]string(nil), paths...)
	TakeBaselineForTest("libroot.protected", InstallProtectedPaths(func() []string { return cp }))
}

// The no-cleanup test setters (SetDirForTest and the class-i readers' global
// setters in config, ai, metadata and deluge) replace a process-wide reader
// the way a test used to assign a config field, and the test's restore of its
// config snapshot (config.ReplaceForTest) used to put that field back. These
// keep that contract: the first no-cleanup change of each reader records how
// to put back what was installed before it, and RestoreBaselinesForTest, which
// config.ReplaceForTest runs, puts every recorded reader back.
var (
	testMu   sync.Mutex
	testUndo = map[string]func(){}
)

// TakeBaselineForTest records undo as the way back for the reader named key,
// unless one is already recorded (the first change since the last
// RestoreBaselinesForTest is the baseline). Test binaries only.
func TakeBaselineForTest(key string, undo func()) {
	if !testing.Testing() {
		panic("libroot.TakeBaselineForTest called outside a test binary")
	}
	testMu.Lock()
	defer testMu.Unlock()
	if _, ok := testUndo[key]; !ok {
		testUndo[key] = undo
	}
}

// settleBaselineForTest runs and forgets the baseline recorded for key, if
// any, before a t-scoped setter installs over it. Without it a baseline an
// earlier test left pending (it changed the reader with a no-cleanup setter
// and its cleanup did not run config.ReplaceForTest) would fire at this
// test's own config.ReplaceForTest and put back the reader from before that
// earlier test, discarding the value this test just scoped to itself.
func settleBaselineForTest(key string) {
	testMu.Lock()
	undo, ok := testUndo[key]
	delete(testUndo, key)
	testMu.Unlock()
	if ok {
		undo()
	}
}

// RestoreBaselinesForTest puts back every reader a no-cleanup test setter
// changed since the last call. It is a no-op outside a test binary, where no
// baseline is ever taken.
func RestoreBaselinesForTest() {
	testMu.Lock()
	undo := testUndo
	testUndo = map[string]func(){}
	testMu.Unlock()
	for _, u := range undo {
		u()
	}
}
