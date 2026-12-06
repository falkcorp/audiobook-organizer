// file: internal/fileops/service.go
// version: 1.2.5
// guid: b8c9d0e1-f2a3-4b5c-6d7e-8f9a0b1c2d3e
// last-edited: 2026-12-02

package fileops

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"
	"github.com/falkcorp/mediacore/library"
)

// ErrPathNotAllowed is returned by BrowseDirectory when the requested path
// is outside the configured allowlist.
var ErrPathNotAllowed = errors.New("path not in allowed directories")

// validateLog carries the detail of a refusal that the returned error leaves out.
var validateLog = logger.New("fileops")

// defaultBrowseAllowPrefixes covers common Linux desktop/server and Docker layouts.
// "/etc/audiobook-organizer" is the packaged-install dir; the prefix match allows
// it (and its subtree) while still denying the rest of /etc (e.g. /etc/passwd).
var defaultBrowseAllowPrefixes = []string{
	"/home",
	"/media",
	"/mnt",
	"/audiobooks",
	"/data",
	"/etc/audiobook-organizer",
}

type FilesystemService struct {
	db database.ImportPathStore
}

func NewFilesystemService(db database.ImportPathStore) *FilesystemService {
	return &FilesystemService{db: db}
}

// allowListPrefixes is the allow-list as configured: the default prefixes,
// RootDir, and the registered import paths, with unset entries left out.
func allowListPrefixes(importPaths []database.ImportPath) []string {
	allowed := make([]string, 0, len(defaultBrowseAllowPrefixes)+len(importPaths)+1)
	allowed = append(allowed, defaultBrowseAllowPrefixes...)

	if config.AppConfig.RootDir != "" {
		allowed = append(allowed, config.AppConfig.RootDir)
	}

	for _, importPath := range importPaths {
		if importPath.Path != "" {
			allowed = append(allowed, importPath.Path)
		}
	}
	return allowed
}

// lexicallyAllowed checks if absPath is within allowed prefixes or import paths
// by spelling alone: it does not look at the filesystem, so a symbolic link
// under a prefix counts as under it. It is half of checkAllowed and is not a
// gate on its own.
func lexicallyAllowed(absPath string, importPaths []database.ImportPath) bool {
	for _, prefix := range allowListPrefixes(importPaths) {
		if prefixContains(absPath, prefix) {
			return true
		}
	}
	return false
}

// prefixContains reports whether absPath is prefix or lies below it, by
// spelling. An empty prefix contains nothing.
func prefixContains(absPath, prefix string) bool {
	if prefix == "" {
		return false
	}
	prefix = strings.TrimRight(prefix, string(os.PathSeparator))
	return absPath == prefix || strings.HasPrefix(absPath, prefix+string(os.PathSeparator))
}

// checkAllowed is the one allow-list test every gate in this package goes
// through (IsAllowedPath, ValidateUserPath, BrowseDirectory, CreateExclusion,
// RemoveExclusion), so they cannot drift apart. absPath must be absolute and
// cleaned. Both halves must hold:
//
//   - lexically, on the path as spelled (lexicallyAllowed); and
//   - on the path with its symbolic links resolved, against the allow-list with
//     its own links resolved (resolvedAllowed). A link that sits under an
//     allowed prefix but points outside it therefore refuses, for a file or
//     for any folder on the way to it. Resolving the allow-list too keeps a
//     symlinked root (a RootDir or import path that is a link, /var ->
//     /private/var on darwin) working: both sides are compared as they are on
//     disk. A path that does not exist yet is resolved through its deepest
//     existing ancestor.
//
// A refusal is the bare ErrPathNotAllowed; the detail is logged.
func checkAllowed(absPath string, importPaths []database.ImportPath) error {
	if !lexicallyAllowed(absPath, importPaths) {
		return ErrPathNotAllowed
	}
	return resolvedAllowed(absPath, importPaths)
}

// isAllowedPath is checkAllowed as a bool.
func isAllowedPath(absPath string, importPaths []database.ImportPath) bool {
	return checkAllowed(absPath, importPaths) == nil
}

// IsAllowedPath reports whether absPath lies within the configured allow-list
// (default prefixes + RootDir + registered import paths), both as spelled and
// with symbolic links resolved (checkAllowed). Exported so callers in other
// packages that perform filesystem operations on request-supplied paths can
// reuse the same gate BrowseDirectory and ValidateUserPath use. absPath should
// be absolute and cleaned, as filepath.Abs returns it.
func IsAllowedPath(absPath string, importPaths []database.ImportPath) bool {
	return isAllowedPath(absPath, importPaths)
}

// IsAllowedResolvedPath is the resolved half of IsAllowedPath for a path whose
// symbolic links are already resolved (filepath.EvalSymlinks): it reports whether
// realPath lies under an allow-list entry with that entry's own links resolved
// too. IsAllowedPath cannot answer for such a path, because its lexical half
// compares the spelling with the allow-list as written, and a library reached
// through a symlinked root (a RootDir or import path that is a link to a pool,
// /var -> /private/var on darwin) has real paths that are not spelled under the
// root. A link that points OUT of every entry is refused, as is a path that
// cannot be resolved (resolvedAllowed fails closed). Callers that hold only a
// request-supplied spelling use ValidateUserPath first and this on the result of
// resolving it.
func IsAllowedResolvedPath(realPath string, importPaths []database.ImportPath) bool {
	return resolvedAllowed(realPath, importPaths) == nil
}

// ValidateUserPath resolves path to an absolute form and verifies it is within
// the allow-list, returning ErrPathNotAllowed otherwise. It is the one-call
// guard for handlers/services that accept a filesystem path from a request and
// then read, write, hash, or scan it (go/path-injection).
//
// "Within the allow-list" is checkAllowed: by spelling and with symbolic links
// resolved, so a link under an allowed prefix that points outside it refuses.
//
// The returned string is the LEXICAL cleaned absolute path, never the resolved
// one: callers compare it with stored FilePath values (path-keyed row lookups,
// versions.CreateIngestVersion's adopt check), and those hold the spelling the
// library was written under.
//
// The check is a point-in-time answer. A link swapped in between this call
// and the caller's open is not caught here (the tag and probe libraries open
// by path); closing that window needs the open itself to be made safe.
func ValidateUserPath(db database.ImportPathStore, path string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("path is required")
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("invalid path: %w", err)
	}
	// absPath is already absolute and cleaned, so cleaning it as a rooted path is
	// the identity: it holds no ".." and no doubled separator, and a relative
	// path has been anchored at the working directory by Abs. It is written this
	// way, once, before anything reads the filesystem, because it is the form
	// CodeQL's go/path-injection treats as sanitised; checkAllowed, resolvedAllowed
	// and the symlink resolve all receive this value and never the raw request
	// path. What bounds the path is the allow-list test in checkAllowed, not this
	// line.
	absPath = filepath.Clean(string(filepath.Separator) + absPath)
	importPaths, err := db.GetAllImportPaths()
	if err != nil {
		return "", fmt.Errorf("failed to check allowed paths: %w", err)
	}
	if err := checkAllowed(absPath, importPaths); err != nil {
		return "", err
	}
	return absPath, nil
}

// resolvedAllowed reports (as nil) that absPath, with its symbolic links
// resolved, lies under one of the allow-list's prefixes with theirs resolved.
// Every other outcome returns the bare ErrPathNotAllowed:
//
//   - the path resolves outside every prefix: a link escapes the allow-list;
//   - the path cannot be resolved (a link cycle, a folder that cannot be read):
//     nothing can be shown about where it points, so it fails closed;
//   - no prefix could be resolved at all, or the only candidates failed to.
//
// The error is deliberately the sentinel and nothing more. Handlers pass
// err.Error() to the client, and where a link points and how the allow-list is
// laid out are not the client's to learn. The detail (the resolved target, the
// allow-list entry that could not be resolved) goes to the server log instead,
// where an operator who sees every path refused can find the entry at fault.
//
// A prefix that cannot be resolved is skipped, not fatal: it is one allowed
// place that nothing can be shown to be under, and the others stay usable.
//
// Where an entry resolves is not constrained to where it is spelled: a RootDir
// or import path that is a link to another folder or volume is a legitimate
// layout (versions/serve_guard.go documents symlinked roots), and the resolved
// path is what a candidate is compared with. Two resolved entries are never
// honoured, because each would admit everything: the root of the filesystem
// ("/", or a drive root on Windows), whether it was spelled that way or is a
// link to it. An entry that cannot be resolved admits nothing on this leg and
// there is no lexical fallback for it: a path that is only lexically under an
// entry that cannot be checked is refused, since the entry may be a link out.
// (A dedicated share mounted at its own folder, such as /mnt/library, is not
// the filesystem root and stays allowed.)
//
// Prefixes are resolved on every call, not cached: this runs once per file in
// whole-library loops, but a cache would let a link re-pointed inside its
// window pass, and the cost is a handful of lstat calls per prefix.
//
// Order. The entries that lexically contain absPath are resolved first and the
// first one the resolved path is under accepts it, so the usual case (a file in
// the library) touches only the entry it is in. The other entries are resolved
// only when none of those matched. That saves time on an ACCEPT only: one hung
// or unreadable entry (a dead network mount registered as an import path) no
// longer slows the check of a path that is under a different entry. A REFUSAL
// still has to consult every entry, and resolving a path that itself sits under
// a hung mount blocks in the kernel whatever the order, so either can stall.
// There is no timeout here: a resolve cannot be interrupted, only abandoned,
// and an abandoned one still holds its thread.
func resolvedAllowed(absPath string, importPaths []database.ImportPath) error {
	resolved, err := resolveExisting(absPath)
	if err != nil {
		validateLog.Debug("path refused: cannot resolve symbolic links in %s: %s",
			logger.SanitizeLogValue(absPath), logger.SanitizeLogValue(err.Error()))
		return ErrPathNotAllowed
	}
	var containing, others []string
	for _, prefix := range allowListPrefixes(importPaths) {
		if !filepath.IsAbs(prefix) {
			// lexicallyAllowed compares against an absolute path, so a relative
			// prefix never matched there and cannot be what let this path in.
			continue
		}
		if prefixContains(absPath, prefix) {
			containing = append(containing, prefix)
		} else {
			others = append(others, prefix)
		}
	}
	var firstBad, firstBadPrefix string
	for _, group := range [][]string{containing, others} {
		for _, prefix := range group {
			rp, err := resolveExisting(filepath.Clean(prefix))
			if err != nil {
				if firstBad == "" {
					firstBad, firstBadPrefix = err.Error(), prefix
				}
				warnEntryFault(prefix, "allow-list entry %s cannot be resolved and admits nothing: %s",
					logger.SanitizeLogValue(prefix), logger.SanitizeLogValue(err.Error()))
				continue
			}
			if isFilesystemRoot(rp) {
				// An entry that is, or has been replaced by a link to, the root
				// of the filesystem would admit every absolute path: IsWithin
				// treats "/" as containing everything. It admits nothing here.
				warnEntryFault(prefix, "allow-list entry %s resolves to the filesystem root %s and is ignored: it would admit every path",
					logger.SanitizeLogValue(prefix), logger.SanitizeLogValue(rp))
				continue
			}
			if pathutil.IsWithin(resolved, rp) {
				return nil
			}
		}
	}
	if firstBad != "" {
		validateLog.Debug("path refused: %s resolves to %s, outside every resolvable allow-list entry; allow-list entry %s cannot be resolved: %s",
			logger.SanitizeLogValue(absPath), logger.SanitizeLogValue(resolved),
			logger.SanitizeLogValue(firstBadPrefix), logger.SanitizeLogValue(firstBad))
		return ErrPathNotAllowed
	}
	validateLog.Debug("path refused: %s resolves to %s, outside the allow-list",
		logger.SanitizeLogValue(absPath), logger.SanitizeLogValue(resolved))
	return ErrPathNotAllowed
}

// entryFaultLogInterval is how often one faulty allow-list entry is reported.
// Not a const so a test can shrink it.
var entryFaultLogInterval = 10 * time.Minute

var entryFaultLogged sync.Map // allow-list entry -> time.Time of the last report

// warnEntryFault reports a fault in the allow-list itself (an entry that cannot
// be resolved, or resolves to the filesystem root) at Warn, at most once per
// entry per entryFaultLogInterval. A fault in the configuration is the operator's
// to fix and is the same on every call, and checkAllowed runs once per file in
// whole-library loops, so an unthrottled line would be one per file. What
// refused one particular path is a Debug line: a request-supplied path decides
// how often that happens, and it must not be able to fill the log.
func warnEntryFault(entry, format string, args ...any) {
	now := time.Now()
	if last, ok := entryFaultLogged.Load(entry); ok && now.Sub(last.(time.Time)) < entryFaultLogInterval {
		return
	}
	entryFaultLogged.Store(entry, now)
	validateLog.Warn(format, args...)
}

// isFilesystemRoot reports whether p is the top of its filesystem namespace:
// "/" on Unix, a drive root such as C:\ on Windows. A parent that is the path
// itself is the one test that holds on both.
func isFilesystemRoot(p string) bool {
	return filepath.Dir(p) == p
}

// resolveExisting is how this file resolves a path and an allow-list entry. A
// variable only so a test can count which entries a check touches.
var resolveExisting = pathutil.ResolveExistingPrefix

type FileInfo struct {
	Name     string `json:"name"`
	Path     string `json:"path"`
	IsDir    bool   `json:"is_dir"`
	Size     int64  `json:"size,omitempty"`
	ModTime  int64  `json:"mod_time,omitempty"`
	Excluded bool   `json:"excluded"`
}

type BrowseResult struct {
	Path     string         `json:"path"`
	Items    []FileInfo     `json:"items"`
	Count    int            `json:"count"`
	DiskInfo map[string]any `json:"disk_info"`
}

func (fs *FilesystemService) BrowseDirectory(_ context.Context, path string) (*BrowseResult, error) {
	if path == "" {
		return nil, fmt.Errorf("path is required")
	}

	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("invalid path: %w", err)
	}

	// Security: Check if path is in allowed directories
	importPaths, err := fs.db.GetAllImportPaths()
	if err != nil {
		return nil, fmt.Errorf("failed to check allowed paths: %w", err)
	}

	if !isAllowedPath(absPath, importPaths) {
		return nil, ErrPathNotAllowed
	}

	entries, err := os.ReadDir(absPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read directory: %w", err)
	}

	items := []FileInfo{}
	for _, entry := range entries {
		sp, err := library.Join(absPath, entry.Name())
		if err != nil {
			// Skip entries that resolve outside the allowed path
			continue
		}
		fullPath := sp.String()
		info, err := entry.Info()
		if err != nil {
			continue
		}

		excluded := false
		if entry.IsDir() {
			spExcl, err := library.Join(fullPath, ".jabexclude")
			if err == nil {
				if _, err := os.Stat(spExcl.String()); err == nil {
					excluded = true
				}
			}
		}

		item := FileInfo{
			Name:     entry.Name(),
			Path:     fullPath,
			IsDir:    entry.IsDir(),
			Excluded: excluded,
		}

		if !entry.IsDir() {
			item.Size = info.Size()
			item.ModTime = info.ModTime().Unix()
		}

		items = append(items, item)
	}

	diskInfo := map[string]any{}
	if stat, err := os.Stat(absPath); err == nil {
		diskInfo = map[string]any{
			"exists":   true,
			"readable": stat.Mode().Perm()&0400 != 0,
			"writable": stat.Mode().Perm()&0200 != 0,
		}
	}

	return &BrowseResult{
		Path:     absPath,
		Items:    items,
		Count:    len(items),
		DiskInfo: diskInfo,
	}, nil
}

func (fs *FilesystemService) CreateExclusion(_ context.Context, path string) error {
	if path == "" {
		return fmt.Errorf("path is required")
	}

	absPath, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("invalid path: %w", err)
	}

	// Security: only allow exclusion files inside allowed directories (same gate
	// as BrowseDirectory) before touching the filesystem (go/path-injection).
	importPaths, err := fs.db.GetAllImportPaths()
	if err != nil {
		return fmt.Errorf("failed to check allowed paths: %w", err)
	}
	if !isAllowedPath(absPath, importPaths) {
		return ErrPathNotAllowed
	}

	stat, err := os.Stat(absPath)
	if err != nil {
		return fmt.Errorf("path not found or inaccessible: %w", err)
	}

	if !stat.IsDir() {
		return fmt.Errorf("path must be a directory")
	}

	sp, err := library.Join(absPath, ".jabexclude")
	if err != nil {
		return fmt.Errorf("invalid path: %w", err)
	}
	// The marker file is written through any link it already is, so it is held
	// to the allow-list on its own, not only the folder around it.
	if !isAllowedPath(sp.String(), importPaths) {
		return ErrPathNotAllowed
	}
	return os.WriteFile(sp.String(), []byte(""), 0644)
}

func (fs *FilesystemService) RemoveExclusion(_ context.Context, path string) error {
	if path == "" {
		return fmt.Errorf("path is required")
	}

	absPath, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("invalid path: %w", err)
	}

	// Security: same allow-list gate as CreateExclusion (go/path-injection).
	importPaths, err := fs.db.GetAllImportPaths()
	if err != nil {
		return fmt.Errorf("failed to check allowed paths: %w", err)
	}
	if !isAllowedPath(absPath, importPaths) {
		return ErrPathNotAllowed
	}

	sp, err := library.Join(absPath, ".jabexclude")
	if err != nil {
		return fmt.Errorf("invalid path: %w", err)
	}
	if err := os.Remove(sp.String()); err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("exclusion not found")
		}
		return fmt.Errorf("failed to remove exclusion: %w", err)
	}
	return nil
}
