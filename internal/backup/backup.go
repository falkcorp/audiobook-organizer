// file: internal/backup/backup.go
// version: 1.23.1
// guid: 8f9e0a1b-2c3d-4e5f-6a7b-8c9d0e1f2a3b
// last-edited: 2026-11-09

package backup

import (
	"archive/tar"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"syscall"

	"github.com/falkcorp/mediacore/library"
)

// handlers). Five copies of a path rule is five chances for the create path and
// the list path to disagree about where backups live, which would surface as
// "the backup succeeded but the list is empty". One resolver, one answer.
//
// A relative configured path is deliberately NOT resolved against the process
// working directory: for a service that is wherever systemd happened to start
// it, which is never a location a person meant to fill with 15 GB archives.
func ResolveDir(configured, dbPath string) string {
	if filepath.IsAbs(configured) {
		return configured
	}
	dir := configured
	if dir == "" {
		dir = "backups"
	}
	if dbPath == "" {
		return dir
	}
	return filepath.Join(filepath.Dir(dbPath), dir)
}

// in-flight checkpoints. It is dedicated so the stale sweep can never reach
// truncated, or tampered with since it was created.
var ErrChecksumMismatch = errors.New("backup archive does not match its recorded checksum")

// ErrArchiveCarriesHNSWSnapshot is returned by ExtractStore, from its scan
// before anything is written (scanArchive), and by extractArchive, for an
// archive with an entry in an HNSW snapshot directory: a path component
// named for it at any depth, or a destination in one of the snapshot
// directories extractArchive is given.
//
// A backup holds one root, the database directory (addToArchive), and the
// snapshot directory sits beside the database, not in it, so no backup this
// program wrote has such an entry. Extracting one would write a graph
// snapshot or a clean-stop marker from a file that has no reason to match
// the restored database, which a boot could then trust (R1-15 round 4).
// Refused rather than skipped: the archive is crafted or foreign, and the
// restore says so instead of restoring the rest of it.
var ErrArchiveCarriesHNSWSnapshot = errors.New("backup archive has an entry in the HNSW snapshot directory")

// ErrArchiveEntryEscapes is returned by ExtractStore, from its scan, and by
// extractArchive, for an archive with an entry whose cleaned name climbs out
// of the restore target ("..", "../x", "x/../../y"). No backup this program wrote has one
// (addToArchive names every entry under the database directory). Such a name
// is refused even when joining it to the target lands back inside: whether
// it does depends on the target's own name, so "x/../../<base>/hnsw/..."
// reaches the snapshot directory of a target named <base> while its bare
// name looks like it leaves (R1-15 round 4, B1-r4).
var ErrArchiveEntryEscapes = errors.New("backup archive has an entry that climbs out of the restore target")

// ErrArchiveEmpty is returned by ExtractStore, from its scan before anything
// is written, and by extractArchive, for an archive with no entries to
// restore: an empty or truncated file (R1-15 round-4 verification review,
// SHOULD-FIX 2).
var ErrArchiveEmpty = errors.New("backup archive has no entries")

// ErrRestoreThroughSymlink is returned by extractArchive for an entry whose
// destination is a symlink: the extraction does not write a file through
// one. A symlink's target is resolved by the kernel from the link's physical
// parent, which a path string cannot settle (R1-15 round-5 verification
// review, B1-r5), and a dangling one would be created by the write.
var ErrRestoreThroughSymlink = errors.New("backup restore does not write a file through a symlink")

// ErrUnresolvableSymlink is returned by extractArchive for a directory it
// must compare with a snapshot directory, or for a snapshot directory, when
// its path, or one of its ancestors, is a symlink that does not resolve: dangling, looping, or one the process may not follow. Such a
// directory has no identity to compare, and a dangling symlink at a snapshot
// directory's path is the more dangerous for it: an entry can create the
// symlink's target, which is the snapshot directory from then on (R1-15
// round-6 verification review, B1-r6). The restore fails closed: nothing is
// compared, so nothing is written.
var ErrUnresolvableSymlink = errors.New("a symlink on the restore's path does not resolve, so where it leads cannot be compared")

// hnswSnapshotDirName is the HNSW snapshot directory's name, beside the
// database (database.HNSWSnapshotDir, which this package does not import;
// TestExtractStore_RefusesAnEntryNamedForTheSnapshotDirectory in
// internal/books/store builds its entry from that function, so the two cannot
// drift apart unnoticed).
const hnswSnapshotDirName = "hnsw"

// entryPath returns the archive entry named name relative to the restore
// target, cleaned the way the extraction resolves it, and false for a name
// that is the target itself: empty once its leading slashes go ("/"), or one
// that cleans to "." ("./", as tar -C <dir> -cf <archive> . writes first, or
// "x/../"). The extraction skips such an entry, and the scan neither counts
// it nor takes the archive's root from it, so the two agree on what an
// archive restores.
func entryPath(name string) (string, bool) {
	trimmed := strings.TrimLeft(filepath.ToSlash(name), "/")
	if trimmed == "" {
		return "", false
	}
	clean := path.Clean(trimmed)
	return clean, clean != "."
}

// entryRefusal says why the archive entry named name may not be extracted,
// wherever the restore goes, or nil. It cleans the name the way the
// extraction does (a leading "/" dropped, then path.Clean), and refuses a
// name that climbs out of the target (ErrArchiveEntryEscapes), checked first,
// then one with the HNSW snapshot directory's name as any of its components
// (ErrArchiveCarriesHNSWSnapshot), compared without case for case-insensitive
// filesystems: "./hnsw/x", "db/../hnsw/x" and "a/HNSW/x" count. Any depth,
// not only beside the archive's root: an archive whose database sits deeper
// than its root (a/b/CURRENT) has its snapshot directory beside the
// database (a/hnsw), and a database later opened there would find a marker
// that entry planted vouching (R1-15 round-8 verification review, N2). No
// real backup has such a component: it holds the database directory, whose
// entries are Pebble's flat file names and its archive directory. Extract
// also checks where each entry actually lands, which names alone cannot
// settle.
func entryRefusal(name string) error {
	clean := path.Clean(strings.TrimLeft(filepath.ToSlash(name), "/"))
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return fmt.Errorf("%w: %q", ErrArchiveEntryEscapes, name)
	}
	for part := range strings.SplitSeq(clean, "/") {
		if strings.EqualFold(part, hnswSnapshotDirName) {
			return fmt.Errorf("%w: %q", ErrArchiveCarriesHNSWSnapshot, name)
		}
	}
	return nil
}

// checksumSidecarPath returns the path of the sidecar file HEAD's CreateBackup
// (internal/testutil/legacybackup since the F8 backup flip) wrote
// next to backupPath, holding a sha256sum(1)-formatted line.
func checksumSidecarPath(backupPath string) string {
	return backupPath + ".sha256"
}

// scanArchive reads the archive at archivePath once, first byte to last, and
// returns its SHA-256 with what the entries scan found: nil, an entryRefusal
// error, ErrArchiveEmpty, or an error for an archive it could not read to
// the end of its entries (a truncated or corrupt one). The digest is "" only
// when the file itself could not be read; after a scan error it still
// covers every byte, so a caller verifying the archive can let a checksum
// mismatch win over what the scan found. ExtractStore runs it before it
// writes anything.
//
// One read serves both because a restore runs on archives of many gigabytes:
// verifying and scanning separately would read the whole archive twice
// before the extraction reads it a third time.
func scanArchive(archivePath string) (sum string, err error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return "", fmt.Errorf("failed to open backup file: %w", err)
	}
	// A failed close counts as a failed read: no digest, so a verifying
	// caller refuses rather than trust it. A scan error already returned
	// takes precedence over it.
	defer func() {
		if cerr := f.Close(); cerr != nil && err == nil {
			sum, err = "", fmt.Errorf("failed to close backup file: %w", cerr)
		}
	}()

	codec, err := SniffCodec(f)
	if err != nil {
		return "", err
	}
	hash := sha256.New()
	src := io.TeeReader(f, hash)
	scanErr := scanEntries(codec, src, filepath.Base(archivePath))
	// Hash what the decompressor did not read: the end of the stream, or
	// everything after a scan error. scanEntries has closed the decompressor
	// by now, and zstd's Close waits for the goroutine that reads its input
	// (Decoder.Close waits on streamWg), so this is the only reader left on
	// src and the hash takes the file's bytes in order, each once.
	if _, err := io.Copy(io.Discard, src); err != nil {
		return "", fmt.Errorf("failed to read backup file: %w", err)
	}
	return hex.EncodeToString(hash.Sum(nil)), scanErr
}

// scanEntries reads every tar header in the archive stream r, written by
// codec, and refuses an entry entryRefusal refuses, and an archive with no
// entry the extraction would count (ErrArchiveEmpty). name is the
// archive's, for the error. It closes the decompressor before it returns
// (scanArchive depends on that).
func scanEntries(codec Codec, r io.Reader, name string) error {
	compReader, err := codec.NewReader(r)
	if err != nil {
		return fmt.Errorf("failed to create %s reader: %w", codec.Name(), err)
	}
	defer compReader.Close()
	tarReader := tar.NewReader(compReader)
	entries := 0
	for {
		header, err := tarReader.Next()
		if err == io.EOF {
			if entries == 0 {
				return emptyArchiveError(name)
			}
			return nil
		}
		if err != nil {
			return fmt.Errorf("failed to read tar header: %w", err)
		}
		if err := entryRefusal(header.Name); err != nil {
			return err
		}
		// The extraction skips an entry that names the target itself, and
		// counts every other one.
		if _, ok := entryPath(header.Name); ok {
			entries++
		}
	}
}

// emptyArchiveError is ErrArchiveEmpty for the archive named name.
func emptyArchiveError(name string) error {
	return fmt.Errorf("%w: backup %s contained no entries: it is empty or truncated, "+
		"and nothing was restored", ErrArchiveEmpty, name)
}

// keepOutDir is a directory a restore must not write into, held by identity
// rather than by path: a path string cannot say where the kernel resolves it
// (a relative symlink resolves from its physical parent, not from the path
// that reached it: R1-15 round-5 verification review, B1-r5), and on a
// case-insensitive filesystem one directory has many spellings (HNSW, or
// hnſw with a long s: S1-r5).
type keepOutDir struct {
	dir string
	// anchor is os.Stat of dir's deepest existing ancestor, dir itself when
	// it exists, and rest the components from the anchor down to dir: empty
	// when dir exists.
	anchor os.FileInfo
	rest   []string
}

// statKeepOut looks dir up as the filesystem stands now. A caller that runs
// over time (the extraction) looks again for each entry: a directory that
// did not exist has no identity until it is made (an earlier entry can make
// its parents, and the server's periodic HNSW export can make the snapshot
// directory during a restore).
//
// A component missing from dir is not the same as one that does not
// resolve: os.Stat fails for both, and os.Lstat tells them apart. A missing
// one is a directory not made yet, which holds' rule for that covers. One
// that exists but does not resolve (a dangling or looping symlink, or any
// error but "does not exist") is refused with ErrUnresolvableSymlink, and so
// is a dangling symlink higher up, which the walk reaches as an ancestor:
// standing its parent's identity and its name in for it, as for a directory
// not made yet, would let an entry create the symlink's target, the
// directory itself from then on (R1-15 round-6 verification review, B1-r6).
func statKeepOut(dir string) (keepOutDir, error) {
	k := keepOutDir{dir: dir}
	cur := absPath(dir)
	for {
		fi, err := os.Stat(cur)
		if err == nil {
			k.anchor = fi
			return k, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return k, fmt.Errorf("%w: %s: %w", ErrUnresolvableSymlink, cur, err)
		}
		if _, lerr := os.Lstat(cur); lerr == nil {
			return k, fmt.Errorf("%w: %s is a symlink to something that does not exist", ErrUnresolvableSymlink, cur)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return k, nil
		}
		k.rest = append([]string{filepath.Base(cur)}, k.rest...)
		cur = parent
	}
}

// statKeepOuts is statKeepOut for each of dirs.
func statKeepOuts(dirs []string) ([]keepOutDir, error) {
	keep := make([]keepOutDir, 0, len(dirs))
	for _, d := range dirs {
		k, err := statKeepOut(d)
		if err != nil {
			return nil, err
		}
		keep = append(keep, k)
	}
	return keep, nil
}

// holds reports whether the existing directory fi, reached on a walk whose
// components still to come are remaining, is k's directory, lies under it,
// or would create it.
//
// While k's directory exists, identity alone decides (os.SameFile); a
// case-variant spelling of it is caught when the walk stats that spelling.
// While it does not exist it has no identity, so its deepest existing
// ancestor's identity and the names below it stand in: a walk that reaches
// that ancestor and goes on through those names, compared without case,
// would create the directory (MkdirAll). strings.EqualFold folds the long s
// too. On a case-sensitive filesystem this refuses a distinct HNSW beside a
// snapshot directory not made yet; refusing a name that close is the safe
// side, and applying the rule only while the directory is absent keeps a
// real HNSW directory usable once the snapshot directory exists.
func (k keepOutDir) holds(fi os.FileInfo, remaining []string) bool {
	if k.anchor == nil || !os.SameFile(fi, k.anchor) || len(remaining) < len(k.rest) {
		return false
	}
	for i, name := range k.rest {
		if !strings.EqualFold(remaining[i], name) {
			return false
		}
	}
	return true
}

// absPath is filepath.Abs, or the cleaned path when the working directory
// cannot be read.
func absPath(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return filepath.Clean(p)
}

// physicalPath returns abs, an absolute and clean path, as the kernel
// resolves it: the deepest prefix of it that exists, resolved with
// filepath.EvalSymlinks, and the components below that prefix, which do not
// exist yet, appended. The prefix is found with os.Lstat, which a symlink
// passes whether or not it resolves, so a dangling or looping symlink is the
// prefix and fails EvalSymlinks: ErrUnresolvableSymlink, as is any error
// but a missing component (ENOENT, or ENOTDIR under a file).
func physicalPath(abs string) (string, error) {
	existing := abs
	var missing []string
	for {
		_, err := os.Lstat(existing)
		if err == nil {
			break
		}
		if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			return "", fmt.Errorf("%w: %s: %w", ErrUnresolvableSymlink, existing, err)
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			break
		}
		missing = append(missing, filepath.Base(existing))
		existing = parent
	}
	resolved, err := filepath.EvalSymlinks(existing)
	if err != nil {
		return "", fmt.Errorf("%w: %s: %w", ErrUnresolvableSymlink, existing, err)
	}
	slices.Reverse(missing)
	return filepath.Join(append([]string{resolved}, missing...)...), nil
}

// landsIn walks p's physical path (physicalPath) from the filesystem root
// down to p itself, stats each directory on the way, and returns the
// keep-out directory one of them is, lies under, or would create. The walk
// stops at the first component that does not exist: nothing below it exists
// either, and what MkdirAll makes there is caught by holds' rule for a
// directory not made yet. A symlinked directory on the way is followed, not
// refused: the database directory itself may be a symlink to another disk.
//
// The walk is over the physical path, not the path as p spells it: a
// symlink on the way to a directory strictly under a keep-out directory has
// that subdirectory's identity, so a walk of the spelled path compared the
// symlink, then names that did not exist yet, and never reached the
// keep-out directory the kernel writes into (R1-15 round-8 verification
// review, B1-r8). The physical path runs through it. An error is
// ErrUnresolvableSymlink: a symlink on p's path that does not resolve, or a
// directory on it that cannot be looked at, so where p lands cannot be told.
func landsIn(p string, keep []keepOutDir) (string, bool, error) {
	phys, err := physicalPath(absPath(p))
	if err != nil {
		return "", false, err
	}
	vol := filepath.VolumeName(phys)
	cur := vol + string(filepath.Separator)
	var parts []string
	if rest := strings.Trim(phys[len(vol):], string(filepath.Separator)); rest != "" {
		parts = strings.Split(rest, string(filepath.Separator))
	}
	for i := 0; ; i++ {
		fi, err := os.Stat(cur)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
				return "", false, nil
			}
			return "", false, fmt.Errorf("%w: %s: %w", ErrUnresolvableSymlink, cur, err)
		}
		for _, k := range keep {
			if k.holds(fi, parts[i:]) {
				return k.dir, true, nil
			}
		}
		if i == len(parts) {
			return "", false, nil
		}
		cur = filepath.Join(cur, parts[i])
	}
}

// extractArchiveRecording opens archivePath and extracts it into targetPath, every
// entry confined to it (library.Join, then checkWithin). ExtractStore runs
// it into a new, private directory once its scan (scanArchive) passed; the
// round-trip tests run it directly. It can fail after writing some files.
//
// snapshotDirs are HNSW snapshot directories no entry may be written into
// (nil: none; ExtractStore's directory is new and private, so none can be
// under it). Entry names alone cannot keep an entry out of them (a symlink
// already in the target, or a target above one), so before it creates
// anything for an entry it compares every directory on the physical path
// to its destination, symlinks resolved, with them by identity (landsIn)
// and refuses one inside any of them (ErrArchiveCarriesHNSWSnapshot), and
// refuses every entry while one of them, or a directory on the entry's own
// path, cannot be compared because a symlink there does not resolve
// (ErrUnresolvableSymlink, R1-15 round-6 verification review, B1-r6; round
// 8, B1-r8). It does not write a file through a symlink
// (ErrRestoreThroughSymlink), nor into a file already at an entry's
// destination: each entry is written to a new file and renamed into place
// (writeEntry), so a hard link there leaves the file it names as it was
// (SF1).
//
// It also records each regular
// file's size and SHA-256 in ledger as the file is written, and the codec the
// archive was read with (nil: record nothing).
func extractArchiveRecording(archivePath, targetPath string, snapshotDirs []string, ledger *entryLedger) error {
	// Open backup file
	backupFile, err := os.Open(archivePath)
	if err != nil {
		return fmt.Errorf("failed to open backup file: %w", err)
	}
	defer backupFile.Close()

	// Pick the decompressor from the archive's own magic bytes rather than from
	// configuration or from the filename. The setting in force today says
	// nothing about how an archive taken months ago was written, and restore is
	// exactly the moment that mismatch would surface.
	codec, err := SniffCodec(backupFile)
	if err != nil {
		return err
	}
	compReader, err := codec.NewReader(backupFile)
	if err != nil {
		return fmt.Errorf("failed to create %s reader: %w", codec.Name(), err)
	}
	defer compReader.Close()
	if ledger != nil {
		ledger.codec = codec.Name()
	}

	// Create tar reader
	tarReader := tar.NewReader(compReader)
	extracted := 0
	// within is the prefix every entry's destination has: the target with a
	// trailing separator.
	within := filepath.Clean(targetPath)
	if !strings.HasSuffix(within, string(filepath.Separator)) {
		within += string(filepath.Separator)
	}
	// changed holds each directory whose entries the extraction changed,
	// synced after the last entry (syncChanged).
	changed := newChangedDirs(filepath.Clean(targetPath))

	// Extract files
	for {
		header, err := tarReader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("failed to read tar header: %w", err)
		}

		// Normalise the archive entry name: strip any leading slashes so that
		// absolute-path entries (e.g. "/etc/passwd") are treated as relative
		// paths inside the target directory — the same behaviour as
		// filepath.Join(root, "/etc/passwd") on Unix, but explicit — and
		// skip an entry that names the target itself (entryPath), as the
		// scan does.
		entryName, ok := entryPath(header.Name)
		if !ok {
			continue
		}
		// ExtractStore's scan refused an archive with such an entry before
		// anything was written; this catches one that changed between the
		// two reads, and the entry is never written either way.
		if err := entryRefusal(header.Name); err != nil {
			return err
		}
		// library.Join validates that the entry stays within targetPath and
		// returns the cleaned path.
		targetSP, err := library.Join(targetPath, entryName)
		if err != nil {
			return fmt.Errorf("archive entry %q escapes target directory: %w", header.Name, err)
		}
		target := targetSP.String()
		// The same containment, as checkWithin's prefix check on the path
		// it returns, the form CodeQL's go/zipslip and go/path-injection
		// credit.
		// library.Join's own check does not cut their flow: it lets the
		// root itself through before its prefix check, so that check does
		// not guard the path it returns (R1-15 round-6 verification review,
		// SF2). entryPath never yields the target itself, so a destination
		// always lies strictly under it.
		target, err = checkWithin(target, within)
		if err != nil {
			return fmt.Errorf("%w: %q", err, header.Name)
		}
		// Where the entry lands decides, by directory identity along its
		// physical path, checked before anything is created for it, its
		// parent directories included. The snapshot directories are looked
		// up again for each entry (statKeepOut), and one that cannot be
		// compared refuses the entry, whatever its destination; so does a
		// symlink on the entry's own path that does not resolve (landsIn).
		keepOut, err := statKeepOuts(snapshotDirs)
		if err != nil {
			return fmt.Errorf("archive entry %q: %w", header.Name, err)
		}
		dir, ok, err := landsIn(target, keepOut)
		if err != nil {
			return fmt.Errorf("archive entry %q: %w", header.Name, err)
		}
		if ok {
			return fmt.Errorf("%w: %q would be written in %s", ErrArchiveCarriesHNSWSnapshot, header.Name, dir)
		}

		// Handle directories and files
		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0775); err != nil {
				return fmt.Errorf("failed to create directory %s: %w", target, err)
			}
			changed.add(filepath.Dir(target))
		case tar.TypeReg:
			// Ensure parent directory exists
			if err := os.MkdirAll(filepath.Dir(target), 0775); err != nil {
				return fmt.Errorf("failed to create parent directory for %s: %w", target, err)
			}
			var src io.Reader = tarReader
			var counted *ledgerReader
			if ledger != nil {
				counted = newLedgerReader(tarReader)
				src = counted
			}
			if err := writeEntry(target, src, os.FileMode(header.Mode)); err != nil {
				return fmt.Errorf("archive entry %q: %w", header.Name, err)
			}
			if counted != nil {
				ledger.add(entryName, counted.n, counted.sum())
			}
			changed.add(filepath.Dir(target))
		default:
			slog.Warn("backup unsupported file type", "type", header.Typeflag, "name", header.Name)
		}
		extracted++
		if afterEntryHook != nil {
			afterEntryHook(header.Name)
		}
	}

	// Extracting nothing is a FAILED restore, not a successful empty one.
	//
	// Without this, a 0-byte or truncated archive restores "successfully" and
	// the caller is told its database was recovered. SniffCodec falls back to
	// the uncompressed codec for any bytes lacking gzip or zstd magic, so an
	// empty file yields a valid empty tar and the loop exits on the first
	// Next(). Before compression was configurable, gzip.NewReader rejected such
	// a file outright; that accidental guard is gone, so the check has to be
	// explicit.
	//
	// Truncated archives are an ordinary event here, not a hypothesis: only the
	// codec-writer error path removes a partial file, so a failure in
	// addToArchive, either Close, Stat or the checksum leaves one behind under a
	// real archive name.
	if extracted == 0 {
		return emptyArchiveError(filepath.Base(archivePath))
	}

	// Each entry's file was synced before its rename (writeEntry), but the
	// renames, and the directories MkdirAll made, live in their directories'
	// entries, which a crash can still lose until those directories are
	// synced. A restore that answered 200 could then come back after a crash
	// as a mix of old and new files.
	return changed.sync()
}

// checkWithin returns target, an entry's destination, when it lies under
// within, the cleaned target with a trailing separator, and
// ErrArchiveEntryEscapes when it does not. A function of its own so a test
// can give it a path that escapes: library.Join refuses every such name
// first, so no archive reaches it (R1-15 round-7 verification review, N6).
// The caller uses the path it returns, which only the prefix check's true
// branch returns; CodeQL credits that, and does not credit a function that
// only returns an error.
func checkWithin(target, within string) (string, error) {
	if !strings.HasPrefix(target, within) {
		return "", ErrArchiveEntryEscapes
	}
	return target, nil
}

// changedDirs is the set of directories whose entries an extraction
// changed: each directory an entry was renamed into or made in, and each
// ancestor of one up to base, the nearest directory that existed before the
// extraction began. A directory MkdirAll made is itself an entry in its
// parent, so its parent changed too; above base, nothing did.
type changedDirs struct {
	base string
	dirs map[string]struct{}
}

// newChangedDirs returns an empty set for an extraction into target.
func newChangedDirs(target string) *changedDirs {
	base := target
	for {
		if _, err := os.Stat(base); err == nil {
			break
		}
		parent := filepath.Dir(base)
		if parent == base {
			break
		}
		base = parent
	}
	return &changedDirs{base: base, dirs: map[string]struct{}{}}
}

// add records dir and its ancestors up to the set's base. dir is always
// at or under base: every destination lies under the target, which is.
func (c *changedDirs) add(dir string) {
	for {
		if _, seen := c.dirs[dir]; seen {
			return
		}
		c.dirs[dir] = struct{}{}
		parent := filepath.Dir(dir)
		if dir == c.base || parent == dir {
			return
		}
		dir = parent
	}
}

// sync syncs every directory in the set, deepest first (syncDir), and
// returns the first failure.
func (c *changedDirs) sync() error {
	dirs := make([]string, 0, len(c.dirs))
	for dir := range c.dirs {
		dirs = append(dirs, dir)
	}
	sort.Slice(dirs, func(i, j int) bool {
		if len(dirs[i]) != len(dirs[j]) {
			return len(dirs[i]) > len(dirs[j])
		}
		return dirs[i] < dirs[j]
	})
	for _, dir := range dirs {
		if err := syncDir(dir); err != nil {
			return fmt.Errorf("failed to sync directory %s: %w", dir, err)
		}
	}
	return nil
}

// afterEntryHook, nil outside tests, runs in extractArchive after each
// entry, with its name.
var afterEntryHook func(name string)

// fsyncFile is (*os.File).Sync. A test replaces it to see which files and
// directories are synced, and when (R1-15 round-7 verification review,
// N14).
var fsyncFile = (*os.File).Sync

// syncDir makes dir's entries durable: the names renamed into it and the
// directories made in it. A variable so a test can see which directories
// a restore syncs.
//
// It does nothing on Windows. Go's File.Sync there is FlushFileBuffers,
// which needs a handle opened for writing, and os.Open opens a directory
// read-only, so a directory has no sync to call; NTFS journals the rename
// itself.
var syncDir = func(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	if err := fsyncFile(d); err != nil {
		return errors.Join(err, d.Close())
	}
	return d.Close()
}

// writeEntry writes the regular file read from r, with mode, at dst: into a
// new file in dst's directory, fsynced, then renamed over dst. A rename
// replaces dst's name, never what it names: a file already at dst that is a
// hard link to a file elsewhere (a snapshot's, or a Pebble checkpoint's,
// which no directory comparison can see) keeps its content under every
// other name it has, where truncating and writing it in place wrote that
// inode (R1-15 round-6 verification review, SF1). It also leaves dst its old
// file, whole, when the entry cannot be written in full.
//
// The new file is made with O_CREATE|O_EXCL (os.CreateTemp), which fails on
// any existing name, a symlink included, so it never follows one. A symlink
// at dst is refused (ErrRestoreThroughSymlink) before anything is written,
// so the restore says so rather than replacing it; the check does not have
// to win a race with whoever planted the link, as the rename replaces a
// symlink put there since, not what it points at.
func writeEntry(dst string, r io.Reader, mode os.FileMode) (err error) {
	if fi, lerr := os.Lstat(dst); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: %s", ErrRestoreThroughSymlink, dst)
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), "."+filepath.Base(dst)+".restoring-*")
	if err != nil {
		return fmt.Errorf("failed to create a file to write %s: %w", dst, err)
	}
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}
	}()
	if _, err = io.Copy(tmp, r); err != nil {
		return fmt.Errorf("failed to write file %s: %w", dst, err)
	}
	if err = tmp.Chmod(mode); err != nil {
		return fmt.Errorf("failed to set permissions on %s: %w", dst, err)
	}
	if err = fsyncFile(tmp); err != nil {
		return fmt.Errorf("failed to sync file %s: %w", dst, err)
	}
	if err = tmp.Close(); err != nil {
		return fmt.Errorf("failed to write file %s: %w", dst, err)
	}
	if err = os.Rename(tmp.Name(), dst); err != nil {
		return fmt.Errorf("failed to move file %s into place: %w", dst, err)
	}
	return nil
}
