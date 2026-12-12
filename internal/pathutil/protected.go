// file: internal/pathutil/protected.go
// version: 1.3.2
// guid: f82848e0-20ca-446c-b8c5-b0e2f209bd51
// last-edited: 2026-12-12

package pathutil

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
)

// ErrProtectedFolderUnresolved marks an UnderProtectedPath failure that is in a
// protected folder (a configured iTunes or import folder), not in the path being
// asked about. Every path would fail the same way until the configuration is
// fixed, so a caller must not blame the path for it.
var ErrProtectedFolderUnresolved = errors.New("a protected folder cannot be resolved")

// maxSymlinkHops bounds the dangling links ResolveExistingPrefix follows by hand,
// so a chain of them is an error. filepath.EvalSymlinks stops at 255 links
// itself, so on a real filesystem this is a second line of defence that a test
// reaches by lowering it. A variable for that reason only.
var maxSymlinkHops = 255

// maxResolveDepth bounds the nested resolution of a relative link's folder; same
// reasoning and same reason for being a variable.
var maxResolveDepth = 40

// ResolveExistingPrefix is filepath.EvalSymlinks for a path that may not
// exist: it resolves the longest existing prefix and re-appends the rest.
// A DANGLING symlink is followed with os.Readlink (a relative target resolves
// against the link's directory), because EvalSymlinks reports only "not
// exist" for it -- a dangling link into a protected tree would otherwise
// resolve to itself and pass. A resolve error other than not-exist (a link
// cycle, a permission error) is returned, and a guard built on this must
// refuse on it. A link cycle, or links nested too deep, is reported as
// syscall.ELOOP (errors.Is), so a caller can tell a path that will never resolve
// from a filesystem that failed to answer.
//
// The result exists to reach a verdict (is this under that folder?). It is not
// a path to open, move, or delete: the check-then-use window is not closed by
// resolving, and for a path that does not exist yet it is a guess at where the
// kernel would create it. Callers keep using the path they were given, after
// the verdict.
func ResolveExistingPrefix(p string) (string, error) {
	return resolveExistingPrefixDepth(p, 0)
}

// evalSymlinksCycleMsg is what filepath.EvalSymlinks says when it gives up on a
// link cycle (path/filepath/symlink.go, go1.27.2: errors.New with exactly this
// text, no path in it).
const evalSymlinksCycleMsg = "EvalSymlinks: too many links"

// evalSymlinksCycle reports whether err is filepath.EvalSymlinks giving up on a
// link cycle. It does so with a plain errors.New, not with ELOOP, so its text is
// all there is to match on, and the match is on the WHOLE text: any other error
// (an lstat failure, say) carries the path, and a folder called "too many links"
// must not turn a permission error into a link cycle.
// TestResolveExistingPrefix_LinkCycleIsELOOP fails if a Go release rewords it.
func evalSymlinksCycle(err error) bool {
	return err != nil && err.Error() == evalSymlinksCycleMsg
}

func resolveExistingPrefixDepth(p string, depth int) (string, error) {
	r, _, err := resolveExistingPrefixExists(p, depth)
	return r, err
}

// resolveExistingPrefixExists is resolveExistingPrefixDepth that also reports
// whether the whole path existed (nothing had to be appended unresolved), so a
// caller that needs to know does not have to stat the result.
func resolveExistingPrefixExists(p string, depth int) (string, bool, error) {
	if depth > maxResolveDepth {
		return "", false, fmt.Errorf("symlink nesting deeper than %d resolving %s: %w", maxResolveDepth, p, syscall.ELOOP)
	}
	var tail []string
	cur := p
	hops := 0
	for {
		r, err := filepath.EvalSymlinks(cur)
		if err == nil {
			for _, t := range slices.Backward(tail) {
				r = filepath.Join(r, t)
			}
			return r, len(tail) == 0, nil
		}
		if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			if evalSymlinksCycle(err) {
				return "", false, fmt.Errorf("%w: %w", err, syscall.ELOOP)
			}
			return "", false, err
		}
		if fi, lerr := os.Lstat(cur); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
			hops++
			if hops > maxSymlinkHops {
				return "", false, fmt.Errorf("more than %d symlinks resolving %s: %w", maxSymlinkHops, p, syscall.ELOOP)
			}
			target, rerr := os.Readlink(cur)
			if rerr != nil {
				return "", false, rerr
			}
			// The target is walked one component at a time against the real
			// location of what is already behind us, never joined and cleaned
			// as text: the kernel applies a ".." after following the folder
			// before it, so "sub/../x" from a link whose "sub" points into a
			// protected tree lands beside that tree's contents, while Clean
			// would collapse it into the link's own folder.
			var base, rest string
			if filepath.IsAbs(target) {
				vol := filepath.VolumeName(target)
				base, rest = vol+string(filepath.Separator), target[len(vol):]
			} else {
				// A relative target is relative to where the link really lives,
				// and that folder may itself be reached through a symlink.
				dir, derr := resolveExistingPrefixDepth(filepath.Dir(cur), depth+1)
				if derr != nil {
					return "", false, derr
				}
				base, rest = dir, target
			}
			next, werr := walkDanglingTarget(base, rest, p, depth+1)
			if werr != nil {
				return "", false, werr
			}
			cur = next
			continue
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			for _, t := range slices.Backward(tail) {
				cur = filepath.Join(cur, t)
			}
			return cur, false, nil
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

// walkDanglingTarget resolves the target of a dangling link component by
// component. base is a real (already resolved) directory the walk starts from
// and rest is the part of the target still to apply. A ".." steps up from the
// real location reached so far, which is what the kernel does after following
// the folder before it. It is refused (an error, so a guard fails closed) when
// what it follows is not a folder: a component that does not exist
// (syscall.EINVAL) or a regular file or a link to one (ENOTDIR, from the
// resolve of "<cur>/.."). The kernel would refuse to open either, and guessing
// a place for it would put a check on a path nothing opens. The last component
// is returned joined but not resolved: the caller's loop follows it, and counts
// a chain of links.
func walkDanglingTarget(base, rest, orig string, depth int) (string, error) {
	cur, exists := base, true
	// Split on the separator bytes only. A rune whose low byte is a separator
	// (U+012F is 0x2F "/" truncated) is part of a name, not a split point.
	comps := strings.FieldsFunc(rest, func(r rune) bool { return r < utf8.RuneSelf && os.IsPathSeparator(uint8(r)) })
	for i, comp := range comps {
		if i == len(comps)-1 && comp != "." && comp != ".." {
			// The last component is left for the caller's loop, which follows
			// it if it is a link in turn and counts it against maxSymlinkHops.
			return filepath.Join(cur, comp), nil
		}
		switch comp {
		case ".":
			continue
		case "..":
			if !exists {
				return "", fmt.Errorf("%q has \"..\" after a component that does not exist while resolving %s: %w", rest, orig, syscall.EINVAL)
			}
			// ".." is applied to a real folder or not at all. EvalSymlinks
			// of "<cur>/.." makes the kernel's answer for cur as a folder: a
			// regular file, or a link to one, is ENOTDIR, and so is every other
			// error. No stat of the path: this is the one resolver, and what
			// it is asked about is the path an allow-list check is about to
			// examine.
			up, err := filepath.EvalSymlinks(cur + string(filepath.Separator) + "..")
			if err != nil {
				return "", fmt.Errorf("%q has \"..\" after %s, which is not a folder, while resolving %s: %w", rest, cur, orig, err)
			}
			cur = up
			continue
		}
		next, existed, err := resolveExistingPrefixExists(filepath.Join(cur, comp), depth)
		if err != nil {
			return "", err
		}
		cur, exists = next, existed
	}
	return cur, nil
}

// protectedRootCacheTTL is how long a resolved set of protected folders is
// reused. The folders are configuration and the links in front of them change
// rarely, and the callers run in whole-library loops, so resolving every folder
// for every path was a stat walk per path per folder. Not a const so tests can
// shrink it. A root that failed to resolve is cached too, as a failure, so it
// stays fail-closed for the whole window and is not re-walked per call.
var protectedRootCacheTTL = 5 * time.Second

// RootError is an UnderProtectedPath failure in a protected folder: the folder
// could not be resolved, so no path can be shown to be outside it. It matches
// ErrProtectedFolderUnresolved and, through Err, the underlying cause (ELOOP for
// a link cycle). Root is the folder as it was configured (the spelling in the
// list passed to UnderProtectedPath), whichever step failed: that is the only
// spelling that exists when the folder cannot even be made absolute, and it is
// the key reportedRootFailures uses, so a failure is cleared by the same name it
// was recorded under.
type RootError struct {
	Root string
	Err  error
	// gen is the failure-clear generation (failureClearGen) when the attempt that
	// failed began; ShouldLogProtectedPathError drops a failure older than the
	// last time its folder resolved.
	gen uint64
}

func (e *RootError) Error() string {
	return fmt.Sprintf("%v: resolve symlinks in %q: %v", ErrProtectedFolderUnresolved, e.Root, e.Err)
}

func (e *RootError) Unwrap() []error { return []error{ErrProtectedFolderUnresolved, e.Err} }

// The failure-report state and the test hooks below share reportedRootFailuresMu,
// so a hook is never read while a test swaps it: callers read through the
// accessors, tests write through setFailureLogHooks / setAbsPath (protected_test.go).
var (
	reportedRootFailuresMu sync.Mutex
	// reportedRootFailures holds, for each folder whose failure has been
	// reported, when it was last reported. A folder that resolves again is removed.
	reportedRootFailures = map[string]time.Time{}
	// failureClearGen counts the times any folder resolved after having been
	// tried; clearedAtGen holds, per folder, the count at its latest such time.
	// A RootError whose attempt began before that is about a folder that has
	// resolved since (a cached failed set still being served), and is not reported.
	failureClearGen uint64
	clearedAtGen    = map[string]uint64{}
	// rootFailureRelogInterval is how long a protected folder that keeps failing
	// to resolve stays unreported after a report.
	rootFailureRelogInterval = time.Hour
	// clock is the time source of the failure log throttle.
	clock = time.Now
	// absPath makes a protected folder absolute; replaceable by tests, because
	// filepath.Abs fails only when the working directory is gone.
	absPath = filepath.Abs
)

// currentFailureGen is the generation a resolve attempt starting now belongs to.
func currentFailureGen() uint64 {
	reportedRootFailuresMu.Lock()
	defer reportedRootFailuresMu.Unlock()
	return failureClearGen
}

// makeAbsolute is absPath, read under the lock.
func makeAbsolute(r string) (string, error) {
	reportedRootFailuresMu.Lock()
	f := absPath
	reportedRootFailuresMu.Unlock()
	return f(r)
}

// ShouldLogProtectedPathError says whether a caller of UnderProtectedPath should
// log err. A failure in a protected folder is the same for every path asked
// about, so it is reported once per folder, then again at most once per
// rootFailureRelogInterval while the folder keeps failing (a process that runs
// for weeks must not go silent about a folder that is still broken), and at once
// when it fails again after having resolved; any other failure is about one path
// and is always reported. A failure from an attempt that began before the folder
// last resolved is not reported at all: it is a cached failed set still being
// served for the rest of its window, and the folder is already fine.
func ShouldLogProtectedPathError(err error) bool {
	if re, ok := errors.AsType[*RootError](err); ok {
		reportedRootFailuresMu.Lock()
		defer reportedRootFailuresMu.Unlock()
		if g, ok := clearedAtGen[re.Root]; ok && g > re.gen {
			return false
		}
		now := clock()
		if last, seen := reportedRootFailures[re.Root]; seen && now.Sub(last) < rootFailureRelogInterval {
			return false
		}
		reportedRootFailures[re.Root] = now
		return true
	}
	return true
}

// clearRootFailure forgets that root's failure was reported, and records that it
// resolved now.
func clearRootFailure(root string) {
	reportedRootFailuresMu.Lock()
	delete(reportedRootFailures, root)
	failureClearGen++
	clearedAtGen[root] = failureClearGen
	reportedRootFailuresMu.Unlock()
}

// protectedRoots is one list of protected folders, made absolute when it is
// created and resolved through symlinks the first time a path needs it. It is
// read-only after that, so any number of goroutines share it.
type protectedRoots struct {
	raw     []string // the folders as configured, parallel to abs
	abs     []string
	absErr  error // a folder that could not be made absolute
	at      time.Time
	once    sync.Once
	resolve []string
	resErr  error // the first folder that could not be resolved
}

var (
	protectedRootCacheMu sync.Mutex
	protectedRootCache   = map[string]*protectedRoots{}
)

// newProtectedRoots makes roots absolute. It touches no cache, so a caller that
// needs the folders as they are on disk right now builds its own.
func newProtectedRoots(roots []string, at time.Time) *protectedRoots {
	pr := &protectedRoots{at: at, raw: roots}
	for _, r := range roots {
		gen := currentFailureGen()
		ra, err := makeAbsolute(r)
		if err != nil {
			pr.absErr = &RootError{Root: r, Err: fmt.Errorf("make absolute: %w", err), gen: gen}
			break
		}
		pr.abs = append(pr.abs, ra)
	}
	return pr
}

// protectedRootsFor returns the shared protectedRoots for roots, creating it (and
// dropping expired ones) when there is no fresh one.
func protectedRootsFor(roots []string) *protectedRoots {
	key := strings.Join(roots, "\x00")
	now := time.Now()
	protectedRootCacheMu.Lock()
	defer protectedRootCacheMu.Unlock()
	if pr := protectedRootCache[key]; pr != nil && now.Sub(pr.at) < protectedRootCacheTTL {
		return pr
	}
	for k, pr := range protectedRootCache {
		if now.Sub(pr.at) >= protectedRootCacheTTL {
			delete(protectedRootCache, k)
		}
	}
	pr := newProtectedRoots(slices.Clone(roots), now)
	protectedRootCache[key] = pr
	return pr
}

// resolved returns the symlink-resolved folders, resolving them on the first
// call only. On a failure it returns the *RootError of the first folder that
// could not be resolved.
func (pr *protectedRoots) resolved() ([]string, error) {
	pr.once.Do(func() {
		out := make([]string, 0, len(pr.abs))
		for i, r := range pr.abs {
			gen := currentFailureGen()
			rr, err := ResolveExistingPrefix(r)
			if err != nil {
				pr.resErr = &RootError{Root: pr.raw[i], Err: err, gen: gen}
				return
			}
			clearRootFailure(pr.raw[i])
			out = append(out, rr)
		}
		pr.resolve = out
	})
	return pr.resolve, pr.resErr
}

// UnderProtectedPath tests whether a file path is in a place the application
// must not delete from, move out of, or write into: under any of the folders in
// roots (import paths, the folders of the iTunes library files), in the frozen
// iTunes tree (books/itunes/**, UnderFrozenITunesTree), inside an "iTunes Media"
// folder, or inside a ".failed/" quarantine folder. It is the shared test for
// the purge, the organizer and the metadata write-back. It is NOT the only
// protected-path check: deluge.ProtectedPathCache is a separate check the
// callers consult alongside it. That cache holds both the Deluge seeding-folder
// list and config.ProtectedPaths (the statically configured protected
// prefixes), and applies the same spelled-and-resolved test to them, and the
// same frozen iTunes rule, with its own copy of the resolved prefixes.
//
// The path is tested in the spelling it is given AND in its symlink-resolved
// spelling, and each root likewise. A file reached through a link that points
// into a protected folder is the same file, and so is any path under a
// protected folder that is itself configured through a link. A path whose
// final element does not exist is resolved through its nearest existing
// parent; a dangling link is followed (ResolveExistingPrefix).
//
// The resolved check only ever ADDS protection. The plain spelling is tested
// first, with no filesystem access beyond the working directory, and a hit there
// is final, so a path that was protected before symlinks were considered still
// is, whatever resolution does.
//
// The folders are made absolute and resolved once per protectedRootCacheTTL for
// a given list, not once per call; resolving the path itself is per call. A
// link that is re-pointed inside that window is therefore not seen until it
// ends, which can only make this answer protect LESS than a fresh look, so a
// caller that deletes uses UnderProtectedPathUncached instead.
//
// Fail closed: if the path or a root cannot be resolved for a reason other than
// not-exist (a link cycle, a permission error), protected is true and err says
// what failed (a *RootError, errors.Is ErrProtectedFolderUnresolved, when it was
// a folder rather than the path). Callers log err with
// ShouldLogProtectedPathError; they must not read it as "could not tell".
// Relative paths and roots are made absolute against the working directory, as
// the checks this replaces did, so an empty root means the working directory
// rather than "no root"; callers skip a root that is not configured.
func UnderProtectedPath(p string, roots []string) (protected bool, err error) {
	return underProtectedPath(p, protectedRootsFor(roots))
}

// UnderProtectedPathUncached is UnderProtectedPath with the folders made
// absolute and resolved afresh for this call, and nothing kept. It is for a
// caller that deletes: UnderProtectedPath can use folders resolved up to
// protectedRootCacheTTL ago, so a link re-pointed into (or out of) a protected
// folder in that window changes the answer of a fresh look but not of the
// cached one, and for a deletion a stale "not protected" is the one wrong answer
// that loses a file. The price is a stat walk per folder per call. A failure in
// a folder is reported and throttled exactly as in UnderProtectedPath.
func UnderProtectedPathUncached(p string, roots []string) (protected bool, err error) {
	return underProtectedPath(p, newProtectedRoots(slices.Clone(roots), time.Now()))
}

func underProtectedPath(p string, set *protectedRoots) (protected bool, err error) {
	abs, aerr := filepath.Abs(p)
	if aerr != nil {
		return true, fmt.Errorf("make %q absolute: %w", p, aerr)
	}
	if set.absErr != nil {
		return true, set.absErr
	}

	if protectedBySpelling(abs, set.abs) {
		return true, nil
	}

	resolved, rerr := ResolveExistingPrefix(abs)
	if rerr != nil {
		return true, fmt.Errorf("resolve symlinks in %q: %w", p, rerr)
	}
	resolvedRoots, rootErr := set.resolved()
	if rootErr != nil {
		return true, rootErr
	}

	// Every pairing of {plain, resolved} path with {plain, resolved} roots; the
	// plain/plain pair already failed above.
	allRoots := append(slices.Clone(set.abs), resolvedRoots...)
	return protectedBySpelling(resolved, allRoots) || protectedBySpelling(abs, resolvedRoots), nil
}

// protectedBySpelling reports whether one spelling of a path is under any of
// roots, in the frozen iTunes tree (books/itunes/**, UnderFrozenITunesTree:
// configuration-independent, so it holds when no iTunes library path is set and
// is applied to the resolved spelling too, which catches a link into the tree),
// or inside an iTunes Media / .failed folder. The substring rules are the
// long-standing ones: "iTunes Media" anywhere in the path, and a ".failed"
// folder with something in it.
func protectedBySpelling(p string, roots []string) bool {
	if UnderFrozenITunesTree(p) {
		return true
	}
	for _, r := range roots {
		if IsWithin(p, r) {
			return true
		}
	}
	if strings.Contains(p, "iTunes Media") || strings.Contains(p, "iTunes%20Media") {
		return true
	}
	return strings.Contains(filepath.ToSlash(p), "/.failed/")
}
