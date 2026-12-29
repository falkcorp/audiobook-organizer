// file: internal/tagger/safe_write.go
// guid: 4a7e1c3b-9f02-4d85-b8e6-2f5a0d3c7b91
//
// WriteTagsSafe / WriteImageSafe — pre-flight guard for all taglib writes.
//
// If the target file lives under a Deluge-managed (protected) path, it is
// first copied into the library via the LibraryImporter before the tag write
// proceeds. This ensures we never modify a file that is still being seeded by
// Deluge, preserving seeding integrity while allowing the organizer to enrich
// metadata.
//
// Both functions delegate the actual write to fileops.WriteTagsSafe, which
// copies the file to a sibling temp file, writes tags into the copy, and
// atomically renames it over the original. This keeps the on-disk state
// consistent even if the process is killed mid-write.
//
// With the create_backups setting on, both also leave the pre-write bytes
// beside the file (fileops.WriteTagsSafeOptions.KeepBackup) unless the
// context opts out with WithoutBackup, which the bulk write-back ops do.

package tagger

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/audioutil"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/fileops"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	taglib "go.senan.xyz/taglib"
)

// PathChecker reports whether a filesystem path is Deluge-protected.
// Satisfied by *deluge.ProtectedPathCache.
type PathChecker interface {
	IsProtected(filePath string) bool
}

// LoadReporter is implemented by a PathChecker whose protected list is
// fetched from somewhere that can be down (*deluge.ProtectedPathCache and the
// Deluge save_path list). Loaded is false until the list has been fetched.
type LoadReporter interface {
	Loaded() bool
}

// ProtectedListLoaded reports whether c's protected list is usable: true for
// a nil checker (nothing is protected) or one that does not report loading,
// else c.Loaded(). A caller that rewrites or moves files must not proceed on
// false: an unloaded list reports "not protected" for every seeding file.
func ProtectedListLoaded(c PathChecker) bool {
	if c == nil {
		return true
	}
	if lr, ok := c.(LoadReporter); ok {
		return lr.Loaded()
	}
	return true
}

// ErrProtectedListNotLoaded means the protected-path list (the Deluge
// save_paths) has never loaded, so whether a path is protected is unknown.
// Errors carrying it also wrap ErrProtectedPathWrite: the file is left alone,
// which callers count as a skip.
var ErrProtectedListNotLoaded = errors.New("the protected-path list (Deluge save paths) has not loaded")

// LibraryImporter copies a protected file into the library root and returns
// the new path. Implementations are expected to be idempotent.
//
// The context is passed through for cancellation; a nil context is treated as
// context.Background() by well-behaved implementations.
type LibraryImporter interface {
	// ImportPath resolves src to a library path, copying if necessary.
	// Returns the effective (possibly new) path to write to. bookFileID is
	// the caller's book_file row for srcPath, or "" when it does not know
	// one; a non-empty ID that does not match the row found at srcPath must
	// be refused (the path index holds one entry per path).
	ImportPath(ctx context.Context, srcPath, bookFileID string) (libraryPath string, err error)
}

// SafeWriteDeps bundles the optional dependencies needed for the pre-flight
// guard. All fields are optional; nil values disable the guard for that
// concern (the write proceeds directly against the original path).
type SafeWriteDeps struct {
	// ProtectedCache checks whether a path is under a Deluge save_path prefix.
	// If nil, no protection check is performed.
	ProtectedCache PathChecker

	// Importer copies a file from a protected path into the library.
	// If nil (and ProtectedCache is set), a protected-path hit is logged but
	// the write still proceeds in-place — callers should always wire both.
	Importer LibraryImporter

	// HashStore, when set, makes the write record the file's new hashes on
	// the book_file row of the file actually written (fileops.WriteTagsSafe's
	// BookFileID/Store). A tag write changes the bytes, so a row left holding
	// the old file_hash makes the next rescan treat the file as replaced.
	//
	// BookFileID is optional: the row the caller already knows for path,
	// which saves the by-path lookup. It is used only when the write lands on
	// path; after a protected-path redirect the row is looked up at the path
	// written (see hashOptions). With the Deluge importer that lookup finds
	// this same row, which ImportToLibrary has repointed to the copy.
	BookFileID string
	HashStore  fileops.BookFileHashRecorder

	// Provenance, when set, receives a FileEventObserved event with the diff
	// when verify_after_write finds the file differs from what was written.
	// When nil, a HashStore that also implements database.FileProvenanceRecorder
	// (the production store does, resolved through any
	// store decorator that opts in via database.StoreUnwrapper) is used.
	Provenance database.FileProvenanceRecorder

	// ForceVerify makes VerifyWritten read the file back even when
	// verify_after_write is off, for a caller whose contract is that the
	// result was checked (metadata.WriteTagProperties, which reverts rely on).
	ForceVerify bool
}

// noBackupKey is the context key WithoutBackup sets. Unexported so only this
// package can set or read it.
type noBackupKey struct{}

// WithoutBackup returns a context under which tag writes leave no .bak-*
// sibling even when create_backups is on. Owner decision D69 (2026-10-09):
// the bulk write-back ops wrap their context with this, because their safety
// net is the provenance ledger and a sibling per file would double the
// library's footprint until the backup-cleanup op runs. Single-book edits do
// not wrap, so they keep backups when the setting is on.
//
// The opt-out rides on the context rather than on SafeWriteDeps because that
// is one package-level value (metadata.SetSafeWriteDeps) shared by single-book
// and bulk writes alike; a flag there would switch backups off everywhere.
func WithoutBackup(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, noBackupKey{}, true)
}

// BackupWanted reports whether a tag write under ctx should keep a .bak-*
// sibling: create_backups is on and ctx carries no WithoutBackup opt-out.
// Writers that call fileops.WriteTagsSafe directly set KeepBackup from it.
func BackupWanted(ctx context.Context) bool {
	if ctx != nil {
		if off, _ := ctx.Value(noBackupKey{}).(bool); off {
			return false
		}
	}
	return config.Snapshot().CreateBackups
}

// writeOptions is hashOptions plus the backup decision. It sets KeepBackup on
// every result, including the empty options hashOptions returns when there is
// no HashStore, so a deps value without one still honours create_backups.
func (deps SafeWriteDeps) writeOptions(ctx context.Context, path, effectivePath string) fileops.WriteTagsSafeOptions {
	o := deps.hashOptions(path, effectivePath)
	o.KeepBackup = BackupWanted(ctx)
	return o
}

// WriteTagsSafe writes tags to path, importing first if the path is protected.
//
// opts is the taglib write option (0 = merge, taglib.Clear = replace-all).
// deps may be zero-value; in that case this is equivalent to a plain
// taglib.WriteTags call wrapped in an atomic copy+rename.
func WriteTagsSafe(ctx context.Context, path string, tags map[string][]string, opts taglib.WriteOption, deps SafeWriteDeps) error {
	if ctx == nil {
		ctx = context.Background()
	}

	effectivePath, err := resolvePath(ctx, path, deps)
	if err != nil {
		return fmt.Errorf("WriteTagsSafe: resolve path: %w", err)
	}

	// Two spellings of one key would be written in map-iteration order; fold
	// them so the write, and the check below, see the same single value.
	tags = FoldTagKeys(tags)

	writeOpts := deps.writeOptions(ctx, path, effectivePath)
	_, postHash, err := fileops.WriteTagsSafe(effectivePath, func(tmpPath string) error {
		return tagWriter(tmpPath, tags, opts)
	}, writeOpts)
	if err != nil {
		return fmt.Errorf("WriteTagsSafe: %w", err)
	}
	// Read effectivePath, not path: after a protected-path redirect the tags
	// are on the library copy and the original was not touched.
	return deps.VerifyWritten(effectivePath, tags, writeOpts.BookFileID, postHash)
}

// tagWriter is the taglib write WriteTagsSafe performs on its temp copy. It is
// a variable so tests can substitute a writer that silently drops a tag.
var tagWriter = writeTags

// writeTags is taglib.WriteTags, keeping the tags it does not name
// (WriteKeepingTags). With taglib.Clear those are to go.
func writeTags(path string, tags map[string][]string, opts taglib.WriteOption) error {
	if opts&taglib.Clear != 0 {
		return writePrepared(path, tags, func() error { return taglib.WriteTags(path, tags, opts) })
	}
	return WriteKeepingTags(path, tags, func() error { return taglib.WriteTags(path, tags, opts) })
}

// UnifyTagNames prepares the temporary copy at path for a TagLib write of tags:
// an MP4 tag the write would otherwise miss, because its name is in another
// case, gets its name in capitals. writePrepared calls it.
func UnifyTagNames(path string, tags map[string][]string) error {
	keys := make(map[string]bool, len(tags))
	for key := range tags {
		keys[strings.ToUpper(key)] = true
	}
	if err := audioutil.UppercaseMP4TagNames(path, keys); err != nil {
		return fmt.Errorf("unify tag names: %w", err)
	}
	return nil
}

// readTags is the production tag reader (see tagReader).
func readTags(path string) (map[string][]string, error) { return taglib.ReadTags(path) }

// WriteTagsInPlace writes tags directly to path with NO copy-and-rename wrapper
// and NO protected-path resolution.
//
// Use this ONLY when the caller is already operating on a temp copy produced by
// an outer fileops.WriteTagsSafe, and has already made the protected-path
// decision on the real path. Writing to a live library file through this
// function bypasses the atomic-rename safety net — call WriteTagsSafe instead.
//
// Why this exists: the write-back path wrapped every tag write in
// fileops.WriteTagsSafe and then called a writer that wrapped it AGAIN. Each
// wrapper hashes the whole file twice and copies it once, so one tag write cost
// four full-file SHA-256 passes and two full-file copies of the audio — and the
// inner pair was discarded, because the inner call passed empty options and
// ignored its return values. On NAS-backed multi-hundred-MB files that redundant
// I/O, not the tag encoding, was the cost of write-back. The inner wrapper also
// protected nothing the outer one did not already cover: if the tag write
// corrupts its target and still returns nil, the outer rename publishes it
// either way.
func WriteTagsInPlace(path string, tags map[string][]string, opts taglib.WriteOption) error {
	if err := writeTags(path, tags, opts); err != nil {
		return fmt.Errorf("WriteTagsInPlace: %w", err)
	}
	return nil
}

// WriteImageSafe embeds cover art into the audio file at path, importing first
// if the path is protected.
//
// data is the raw image bytes (JPEG, PNG, etc.).
// deps may be zero-value; in that case this is equivalent to a plain
// taglib.WriteImage call wrapped in an atomic copy+rename.
func WriteImageSafe(ctx context.Context, path string, data []byte, deps SafeWriteDeps) error {
	if ctx == nil {
		ctx = context.Background()
	}

	effectivePath, err := resolvePath(ctx, path, deps)
	if err != nil {
		return fmt.Errorf("WriteImageSafe: resolve path: %w", err)
	}

	_, _, err = fileops.WriteTagsSafe(effectivePath, func(tmpPath string) error {
		return WriteKeepingTags(tmpPath, nil, func() error { return taglib.WriteImage(tmpPath, data) })
	}, deps.writeOptions(ctx, path, effectivePath))
	if err != nil {
		return fmt.Errorf("WriteImageSafe: %w", err)
	}
	return nil
}

// ResolvePathForWrite returns the path to actually write to.
// If the path is protected and an Importer is configured, it imports the file
// and returns the new library path. Otherwise it returns path unchanged.
//
// Exported so that build-variant packages (e.g. metadata/taglib_cgo.go) can
// call the same resolution logic without duplicating it.
func ResolvePathForWrite(ctx context.Context, path string, deps SafeWriteDeps) (string, error) {
	return resolvePath(ctx, path, deps)
}

// ErrProtectedPathWrite is returned when a write would land on a protected
// path: no importer is configured, or the import did not move the write off
// the protected path. The file is not touched.
var ErrProtectedPathWrite = errors.New("refusing to write a protected path in place")

// resolvePath is the internal implementation used by WriteTagsSafe, WriteImageSafe,
// and ResolvePathForWrite.
func resolvePath(ctx context.Context, path string, deps SafeWriteDeps) (string, error) {
	if deps.ProtectedCache == nil {
		return path, nil
	}

	// An unloaded Deluge list says "not protected" for every seeding file.
	// Refuse rather than write on that answer.
	if !ProtectedListLoaded(deps.ProtectedCache) {
		return "", fmt.Errorf("not writing %s: %w: %w", path, ErrProtectedListNotLoaded, ErrProtectedPathWrite)
	}

	if !deps.ProtectedCache.IsProtected(path) {
		return path, nil
	}

	// Path is protected.
	slog.Info("safe_write importing protected path before tag write", "path", path)

	if deps.Importer == nil {
		// A protected file is never written in place. Until 2026-09-13 this
		// logged a Warn and wrote anyway, changing a file a torrent client is
		// seeding. Production wires both fields together.
		return "", fmt.Errorf("protected path %s has no library importer: %w", path, ErrProtectedPathWrite)
	}

	libraryPath, err := deps.Importer.ImportPath(ctx, path, deps.BookFileID)
	if err != nil {
		return "", fmt.Errorf("import protected path %s: %w", path, err)
	}
	// An importer can hand back a path that is still protected: ImportToLibrary
	// returns the row's current path when the row is already marked imported,
	// which is the protected source again if the row was pointed back at it.
	// Writing there is the in-place write this guard exists to prevent.
	if libraryPath == "" || deps.ProtectedCache.IsProtected(libraryPath) {
		return "", fmt.Errorf("import of protected path %s left the write on %q: %w", path, libraryPath, ErrProtectedPathWrite)
	}

	slog.Info("safe_write imported protected path before tag write", "src", path, "dest", libraryPath)
	return libraryPath, nil
}

// hashOptions returns the fileops.WriteTagsSafe options that record this
// write's hashes on the book_file row of the file actually written.
//
// When the write lands on path, that is deps.BookFileID if the caller gave one,
// else the row at path. When the protected-path guard sent the write to a
// library copy (effectivePath != path), the row is looked up at the copy. With
// the Deluge importer that is the caller's own row: ImportToLibrary repoints
// the existing row to the copy and creates no second row, so the lookup finds
// deps.BookFileID's row, now naming the path written. Looking it up rather
// than reusing the ID ties the rule to the file written, not to how an
// importer records the copy. The native (cgo) taglib writer follows the same
// rule: it resolves the redirect first and records at the resolved path.
func (deps SafeWriteDeps) hashOptions(path, effectivePath string) fileops.WriteTagsSafeOptions {
	if deps.HashStore == nil {
		return fileops.WriteTagsSafeOptions{}
	}
	if effectivePath == path && deps.BookFileID != "" {
		return fileops.WriteTagsSafeOptions{BookFileID: deps.BookFileID, Store: deps.HashStore}
	}
	o := fileops.HashOptionsForPath(deps.HashStore, effectivePath)
	if effectivePath != path && o.BookFileID == "" {
		logger.New("tagger").Info("safe_write: write went to library copy %s, but no book_file row names it; its hashes are not recorded",
			logger.SanitizeLogValue(effectivePath))
	}
	return o
}
