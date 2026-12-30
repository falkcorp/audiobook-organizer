// file: core/archtest/tags.go
// guid: d84b6086-3c43-4dad-a2b5-49dbff0d7005

package archtest

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
)

// TagSet is one (GOOS, CGO_ENABLED, build tags) combination that CI or
// goreleaser builds (03 §3.5.1 item 4).
type TagSet struct {
	// Name labels the set in failure messages.
	Name string
	// GOOS is the target OS; "" means the host's.
	GOOS string
	// CGOEnabled is "0" or "1"; "" inherits the environment.
	CGOEnabled string
	// Tags are the -tags values; nil is the default set.
	Tags []string
	// Patterns, when non-nil, restricts the set to these package patterns and
	// to a module that holds them: a set whose pattern directory does not exist
	// under the loaded module is skipped. No set uses it today.
	Patterns []string
}

// TagSets returns 03 §3.5.1 item 4's one list of (GOOS, tag set) pairs, a
// fresh slice on every call (R5: no exported package-level slice). Tools that
// need every file's imports (TestCoreImportsOnlyCore, TestCoreHoldsNoAppKeyNames,
// NoInit, later NoKernelImports and SDKOnly) load the union over all of them,
// because a default-tag go list reports a build-tagged file only under
// IgnoredGoFiles, without its imports.
//
// unitlifecycle is the tag of core/kernel/fakemigration_hook.go, the test-only
// fake migration that 09 §9.2.1's unit-lifecycle job builds into its binary.
// schedparity is the tag of core/kernel/schedparity_starter.go, the kernel's
// schedule stager that the app's schedule parity test starts through
// (internal/books, make test-schedparity); no other set carries it, and
// TestScheduleParityTag_InNoReleaseBuild fails if one does.
func TagSets() []TagSet {
	return []TagSet{
		{Name: "default"},
		{Name: "bench", Tags: []string{"bench"}},
		{Name: "integration", Tags: []string{"integration"}},
		{Name: "pprof", Tags: []string{"pprof"}},
		{Name: "race", Tags: []string{"race"}},
		{Name: "native_taglib", Tags: []string{"native_taglib"}},
		{Name: "unitlifecycle", Tags: []string{"unitlifecycle"}},
		{Name: "schedparity", Tags: []string{"schedparity"}},
		{Name: "image", Tags: []string{"embed_frontend", "fts5", "native_taglib"}},
		{Name: "darwin", GOOS: "darwin", CGOEnabled: "0", Tags: []string{"embed_frontend"}},
	}
}

// DefaultTagSet returns only the default set: the graph a plain go list sees.
func DefaultTagSet() []TagSet {
	return []TagSet{{Name: "default"}}
}

// DistinctTagSets returns sets without each one that selects the same non-test
// files in every package of the main module at dir as an earlier set. A
// type-checked scan of the module needs one load per distinct selection: what an
// identifier of the module resolves to depends on the module's own files and on
// dependencies, which cannot name the module's types. The dropped sets are not
// free otherwise: "race" and "darwin" pick other files in the standard library,
// so a load under them compiles export data for the whole graph again.
//
// A set restricted to its own Patterns is always kept. A package's list error is
// left to the caller's load, which keeps the set that has it unless an earlier
// set lists the same files.
func DistinctTagSets(dir string, sets []TagSet) ([]TagSet, error) {
	keys := make([]string, len(sets))
	errs := make([]error, len(sets))
	var wg sync.WaitGroup
	for i, set := range sets { // one go list per tag set, as in Load
		if set.Patterns != nil {
			continue
		}
		wg.Go(func() {
			pkgs, err := goList(dir, set, []string{"./..."})
			if err != nil {
				errs[i] = fmt.Errorf("%w (tag set %s): %v", errLoad, set.Name, err)
				return
			}
			keys[i] = selectionKey(pkgs)
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	var out []TagSet
	seen := map[string]bool{}
	for i, set := range sets {
		if set.Patterns == nil {
			if keys[i] == "" {
				return nil, fmt.Errorf("%w: tag set %s lists no package of the module at %s", errLoad, set.Name, dir)
			}
			if seen[keys[i]] {
				continue
			}
			seen[keys[i]] = true
		}
		out = append(out, set)
	}
	return out, nil
}

// selectionKey is the main module's packages of one listing with the non-test
// files each selects, sorted.
func selectionKey(pkgs []listPackage) string {
	var lines []string
	for _, lp := range pkgs {
		if lp.ForTest != "" || strings.HasSuffix(lp.ImportPath, ".test") || lp.Module == nil || !lp.Module.Main {
			continue
		}
		lines = append(lines, lp.ImportPath+"="+strings.Join(lp.GoFiles, ",")+";"+strings.Join(lp.CgoFiles, ","))
	}
	slices.Sort(lines)
	return strings.Join(lines, "\n")
}
