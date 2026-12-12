// file: core/storage/restorejournal/createfs.go
// version: 1.0.7
// guid: 69d7e9b2-f1ed-433f-bf6d-12935c2dd31e
// last-edited: 2026-12-12

package restorejournal

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
)

// The files of one swap under <stateDir>/restore/<id>/ (05-backup §5B.3.4,
// 05-storage §5S.3.15). Every stager and the swapper name them through
// these, so the in-flight probe of the rollback guard, of the kernel and of
// restoreswap reads one layout.
const (
	PendingName  = pendingName  // restore/pending.json: the one intent slot
	InflightName = inflightName // restore/<id>/inflight.json: the swap has started
	RejectedName = "rejected.json"
	JournalName  = "journal.json" // JSON Lines, one Record per line
)

// Dir is <stateDir>/restore, the directory of the slot and every journal.
func Dir(stateDir string) string { return filepath.Join(stateDir, restoreDir) }

// SwapLockName is the swap lock's file, directly under the state directory:
// outside restore/, so the slot's probe never reads it, and kept by every
// reset (Kept), so no swap moves or deletes it. storage.LockSwapShared and
// LockSwapExclusive take it (R1-25 review B1).
const SwapLockName = "swap.lock"

// SwapLockPath is <stateDir>/swap.lock, the swap lock's one path.
func SwapLockPath(stateDir string) string { return filepath.Join(stateDir, SwapLockName) }

// PendingPath is the one intent slot, <stateDir>/restore/pending.json.
func PendingPath(stateDir string) string { return filepath.Join(Dir(stateDir), pendingName) }

// JournalDir is <stateDir>/restore/<id>, which holds the swap's journal, its
// in-flight or rejected file and the state-directory set-aside.
func JournalDir(stateDir, id string) string { return filepath.Join(Dir(stateDir), id) }

// CreateIntentFS is CreateIntent through fs: the one create of the slot.
// CreateIntent is CreateIntentFS over vfs.Default; tests and the crash
// matrix stage through an in-memory fs with the same code.
//
// Order: restore/ created and synced into the state directory, the
// in-flight probe (ErrSwapPending while any swap is in flight), a temp file
// written and fsynced, link(2) to pending.json (EEXIST → ErrSwapPending, the
// temp removed), the temp removed, the directory fsynced. link(2) is the
// exclusion between writers, across processes, with no mutex: two creates
// race on one name and exactly one wins. The probe and the link are two
// steps, so a P0a that renames pending.json to inflight.json between them is
// not seen: stage only after P0a or with the service stopped (CreateIntent).
//
// Once the link succeeded the result says what P0a will find (R1-21 review
// m1): a directory fsync that fails then is undone (pending.json taken back
// and the directory synced) and reported; when the take-back cannot be made
// durable either, the intent is put back and the result wraps
// ErrIntentUnsynced: it is staged, and a crash may still lose it.
func CreateIntentFS(fs vfs.FS, stateDir string, in Intent) error {
	if stateDir == "" || !filepath.IsAbs(stateDir) {
		return fmt.Errorf("restorejournal: state directory %q is not an absolute path", stateDir)
	}
	if !ValidID(in.ID) {
		return fmt.Errorf("restorejournal: intent id %q is not one path segment", in.ID)
	}
	dir := Dir(stateDir)
	if err := MkdirAllSynced(fs, stateDir, dir); err != nil {
		return err
	}
	if ids, err := InFlightIDs(fs, stateDir); err != nil {
		return err
	} else if len(ids) > 0 {
		return fmt.Errorf("%w (in flight: %s)", ErrSwapPending, ids[0])
	}
	b, err := json.Marshal(in)
	if err != nil {
		return fmt.Errorf("restorejournal: encode intent: %w", err)
	}
	tmp, err := writeTempFS(fs, dir, b)
	if err != nil {
		return err
	}
	pending := filepath.Join(dir, pendingName)
	linkErr := fs.Link(tmp, pending)
	rmErr := fs.Remove(tmp)
	switch {
	case errors.Is(linkErr, os.ErrExist):
		return errors.Join(ErrSwapPending, tempLeft(tmp, rmErr))
	case linkErr != nil:
		return errors.Join(fmt.Errorf("restorejournal: link %s: %w", pending, linkErr), tempLeft(tmp, rmErr))
	}
	// The intent is linked and durable once the directory is synced. A temp
	// name that would not go away is a stray dot-file beside it, not a failed
	// create, so it does not turn a created intent into an error the caller
	// would retry.
	if err := syncDirFS(fs, dir); err != nil {
		return takeBack(fs, dir, pending, err)
	}
	return nil
}

// ErrIntentUnsynced: CreateIntentFS linked the intent into the slot and
// could neither make the link durable nor take it back durably, so the
// intent stands, staged, and a crash may lose it (R1-21 review m1). A caller
// reports the create as done, with a warning, never as failed: P0a applies
// what the slot holds.
var ErrIntentUnsynced = errors.New("restorejournal: the intent is staged but its directory was not synced")

// takeBack undoes a linked intent whose directory fsync (cause) failed:
// pending.json is renamed to a dot-name that no reader opens and the
// directory is synced, so its absence is durable and the create fails with
// cause; the dot-name is then removed. When that sync fails too the intent
// is renamed back, so the slot holds what the result says (ErrIntentUnsynced).
// A rename back that fails leaves the slot free with an error result; a
// crash before any later sync may still bring the intent back, which three
// failed operations in one directory can only report.
func takeBack(fs vfs.FS, dir, pending string, cause error) error {
	aside, err := tempName(dir)
	if err != nil {
		return errors.Join(ErrIntentUnsynced, cause, err)
	}
	if err := fs.Rename(pending, aside); err != nil {
		return errors.Join(ErrIntentUnsynced, cause, fmt.Errorf("restorejournal: take back %s: %w", pending, err))
	}
	if err := syncDirFS(fs, dir); err != nil {
		if rerr := fs.Rename(aside, pending); rerr != nil {
			return errors.Join(cause, err, fmt.Errorf("restorejournal: put back %s (the slot is free; a crash may restore it): %w", pending, rerr))
		}
		return errors.Join(ErrIntentUnsynced, cause, err)
	}
	return errors.Join(cause, tempLeft(aside, fs.Remove(aside)))
}

// MkdirAllSynced creates dir and its missing parents (0700) through fs and
// fsyncs the parent of every directory it created and of every directory
// from dir up to root, created or found, so the chain survives a crash
// before anything is linked or renamed into it: restore/ before an intent
// (R1-21 review m2), and every directory the swap creates (restoreswap). A
// directory found existing is not known durable: an earlier attempt may
// have created it and failed its parent's fsync, and a step that renames
// into it on the strength of a Stat loses what it renamed in a crash (review
// M6, found by the crash matrix's nested faults). root is a directory known
// durable that holds dir; root == dir syncs the parents of created
// directories only. A dir outside root is an error.
func MkdirAllSynced(fs vfs.FS, root, dir string) error {
	root, dir = filepath.Clean(root), filepath.Clean(dir)
	if dir != root && !InTree(dir, root) {
		return fmt.Errorf("restorejournal: %s is not inside %s", dir, root)
	}
	var created []string
	for d := dir; filepath.Dir(d) != d; d = filepath.Dir(d) {
		if _, err := fs.Stat(d); err == nil {
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("restorejournal: stat %s: %w", d, err)
		}
		created = append(created, d)
	}
	if len(created) > 0 {
		if err := fs.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("restorejournal: create %s: %w", dir, err)
		}
	}
	synced := map[string]bool{}
	syncParent := func(d string) error {
		p := filepath.Dir(d)
		if synced[p] {
			return nil
		}
		synced[p] = true
		return syncDirFS(fs, p)
	}
	for _, d := range created {
		if err := syncParent(d); err != nil {
			return err
		}
	}
	for d := dir; d != root; d = filepath.Dir(d) {
		if err := syncParent(d); err != nil {
			return err
		}
	}
	return nil
}

// IDRandomBytes is the random part of an intent ID, in bytes: 128 bits from
// crypto/rand. The ID names the restore that owns a hook completion record
// (kernel hookRunKey) and the run a crash resumes, so no two restores, on one
// host or two, share one.
const IDRandomBytes = 16

// IDTimeLayout is the readable prefix of an intent ID. Nothing parses it, but
// two things read the IDs in name order (the newest applied restore, the order
// of a rewrite's journals), so it stays the first segment.
const IDTimeLayout = "20060102T150405Z"

// NewID is a fresh intent ID: the UTC time, a dash, and IDRandomBytes random
// bytes as lower-case hex, one path segment. Every stager of an intent
// (kernel restore-offline, a reset, backup's staged restore, HEAD's) mints it
// here, so there is one length to keep. IDs staged before this form had 8 hex
// digits; ValidID and every reader still take them.
func NewID(now time.Time) string {
	var b [IDRandomBytes]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read never returns an error (Go 1.24: it crashes the process instead)
	return now.UTC().Format(IDTimeLayout) + "-" + hex.EncodeToString(b[:])
}

// ValidID reports an intent id that names a directory of its own under
// restore/: one path segment, not empty, "." or "..". Every reader and
// writer of an intent checks it, since restore/.. is the state directory.
func ValidID(id string) bool {
	return id != "" && id != "." && id != ".." && filepath.Base(id) == id
}

// InFlightIDs lists the ids of every restore/<id>/inflight.json under
// stateDir, sorted: the one in-flight probe (05-storage §5S.3.7 "reader
// check", the sudoers find of the rollback guard). At most one exists under
// the one-slot rule; a caller that finds more halts. A missing restore
// directory is no swap, and a file in it (restore/rejected-<time>.json, a
// temp) holds none: only a directory is probed, so the probe does not lean
// on each filesystem's error for a path through a file.
func InFlightIDs(fs vfs.FS, stateDir string) ([]string, error) {
	dir := Dir(stateDir)
	names, err := fs.List(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("restorejournal: probe %s: %w", dir, err)
	}
	var ids []string
	for _, n := range names {
		if n == pendingName || n[0] == '.' {
			continue
		}
		if di, err := fs.Stat(filepath.Join(dir, n)); errors.Is(err, os.ErrNotExist) || (err == nil && !di.IsDir()) {
			continue
		} else if err != nil {
			return nil, fmt.Errorf("restorejournal: probe %s: %w", filepath.Join(dir, n), err)
		}
		fi, err := fs.Stat(filepath.Join(dir, n, inflightName))
		switch {
		case err == nil && !fi.IsDir():
			ids = append(ids, n)
		case err == nil, errors.Is(err, os.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
		default:
			return nil, fmt.Errorf("restorejournal: probe %s: %w", filepath.Join(dir, n), err)
		}
	}
	slices.Sort(ids)
	return ids, nil
}

// writeTempFS writes b to a new temp file in dir through fs, fsynced and
// closed, made 0600 (ChmodFS) before b is written; a temp that cannot be
// made private is removed with nothing written to it.
func writeTempFS(fs vfs.FS, dir string, b []byte) (string, error) {
	name, err := tempName(dir)
	if err != nil {
		return "", err
	}
	f, err := fs.Create(name, vfs.WriteCategoryUnspecified)
	if err != nil {
		return "", fmt.Errorf("restorejournal: create temp intent: %w", err)
	}
	if err := ChmodFS(fs, name, 0o600); err != nil {
		return "", errors.Join(fmt.Errorf("restorejournal: create temp intent: %w", err), f.Close(), fs.Remove(name))
	}
	_, werr := f.Write(b)
	serr := f.Sync()
	cerr := f.Close()
	if err := errors.Join(werr, serr, cerr); err != nil {
		return "", errors.Join(fmt.Errorf("restorejournal: write temp intent: %w", err), fs.Remove(name))
	}
	return name, nil
}

// ChmodFS sets mode on path, a file fs just created, before anything is
// written to it (SEC-9: a state file can hold secrets and is 0600). vfs.FS
// has no chmod, so ChmodFS fails closed on a filesystem it cannot see into:
// on the real one (vfs.Root(fs) == vfs.Default, which sees through a
// wrapper such as errorfs) it is os.Chmod; an in-memory one (*vfs.MemFS)
// keeps no modes and needs none; any other is an error, since a file it
// created may be a real one left at the umask's mode. A caller removes the
// file and writes nothing to it when ChmodFS fails.
func ChmodFS(fs vfs.FS, path string, mode os.FileMode) error {
	root := vfs.Root(fs)
	if root == vfs.Default {
		if err := os.Chmod(path, mode); err != nil {
			return fmt.Errorf("restorejournal: chmod %s: %w", path, err)
		}
		return nil
	}
	if _, mem := root.(*vfs.MemFS); mem {
		return nil
	}
	return fmt.Errorf("restorejournal: cannot make %s mode %o: filesystem %T is neither the real one nor in memory", path, mode, root)
}

// tempName is a new dot-name for an intent file in dir: InFlightIDs and P0a
// skip a name starting with a dot.
func tempName(dir string) (string, error) {
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return "", fmt.Errorf("restorejournal: temp name: %w", err)
	}
	return filepath.Join(dir, "."+pendingName+".tmp-"+hex.EncodeToString(suffix[:])), nil
}

// syncDirFS fsyncs dir through fs so a create, link or remove in it is
// durable.
func syncDirFS(fs vfs.FS, dir string) error {
	d, err := fs.OpenDir(dir)
	if err != nil {
		return fmt.Errorf("restorejournal: open %s: %w", dir, err)
	}
	serr := d.Sync()
	cerr := d.Close()
	if err := errors.Join(serr, cerr); err != nil {
		return fmt.Errorf("restorejournal: fsync %s: %w", dir, err)
	}
	return nil
}
