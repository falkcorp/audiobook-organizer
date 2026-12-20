// file: core/kernel/restore.go
// guid: df7b5c69-060a-442f-82e8-4d31243a2ea3

package kernel

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"

	"github.com/falkcorp/mediacore/backup/journal"
	"github.com/falkcorp/mediacore/internal/authstore"
	"github.com/falkcorp/mediacore/internal/bootseam"
	"github.com/falkcorp/mediacore/internal/restoreswap"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/restorejournal"
)

// Errors of storage restore-offline (05-storage §5S.3.12).
var (
	// ErrAcceptLossRequired: the source is a served or completed checkpoint
	// or an archive, so the restore discards every write made since it was
	// taken ("Loss"); rerun with --accept-loss.
	ErrAcceptLossRequired = errors.New("kernel: this restore discards every write made since its source was taken; rerun with --accept-loss")
	// ErrNotLatestCheckpoint: --checkpoint names a checkpoint other than the
	// latest upgrade attempt's, which would also discard a later upgrade's
	// work ("Sources").
	ErrNotLatestCheckpoint = errors.New("kernel: only the checkpoint of the latest upgrade attempt of this store is restored")
)

// RestoreOfflineRequest is storage restore-offline's flags (05-storage
// §5S.3.12): exactly one of Checkpoint and Archive (an absolute path), and
// Into for the rehearsal copy. Keyring and GapFill (--keyring, --gap-fill;
// absolute paths) are the files an archive does not carry: the keyring export
// that puts the install's secrets key back (05-config §2.4) and the off-host
// gap-fill config.yaml (05-config §1.12.2). A checkpoint holds its own copies
// of both, so they go with Archive only.
type RestoreOfflineRequest struct {
	Checkpoint  string
	Archive     string
	Into        string
	Keyring     string
	GapFill     string
	AcceptLoss  bool
	RequestedBy string
}

// RestoreOfflineResult is what RestoreOffline did, for the command to print.
type RestoreOfflineResult struct {
	Source     string // the checkpoint with its time and status, or the archive
	ID         string // the swap's journal (in place)
	Escaped    bool   // a failed checkpoint restore was finished (applied_offline)
	Superseded string // the pending intent rejected as superseded, "" when none
	Into       string // the copy (--into)
	IntoState  string // the copy's state files (--into)
	Warnings   []string
}

// RestoreOffline is storage restore-offline (05-storage §5S.3.12), the one
// restore that runs without booting the app, with the service stopped:
//
//   - --checkpoint restores only the checkpoint the store's pointer names,
//     the latest upgrade attempt's, and only while its store copy is still
//     the record's (open, served or completed); a record of another install
//     than the live store's is refused;
//   - --archive restores an archive through Config.ArchiveExtract into the
//     swap's staging directory, refused when the extracted store does not
//     open read-only. --keyring and --gap-fill (archive only) bring back
//     the files an archive does not carry: the operator's copy of the
//     keyring export and of the off-host gap-fill config.yaml, each staged
//     under its state-file label and replacing the live file of that label,
//     set aside like every replaced state file, each staged on its own
//     target's filesystem as a checkpoint's are; a source with no such file
//     never removes or replaces the live one. A legacy archive restored
//     without --gap-fill warns what then migrates empty. In --into they
//     are copied to <into>.state/<label>;
//   - every form, in place or --into, refuses before anything else unless
//     this process is the state directory's owner (storage.ErrNotStateDirOwner,
//     R1-25 review B-1): the journal directories, the state files it puts
//     back and the extracted store, and --into's copy, the scratch area
//     and the sweep lock in the checkpoint directory, must be the
//     service's to read, replace and sweep;
//   - in place, the swap lock is taken exclusively and held until the restore
//     returns (R1-25 review B1): a service that runs or is starting
//     holds it shared, so the restore refuses with ErrServiceRunning, and no
//     service starts while it swaps; then the swap slot is read before
//     anything is staged (a swap in flight it cannot escape refuses,
//     naming it); a served or completed checkpoint and every archive need
//     --accept-loss; the store's lock refuses an opener that takes no swap
//     lock (ErrStoreHeld); the source store opens read-only with this
//     build's guard (a store this build refuses is never staged); each
//     state file the checkpoint holds is copied into a staging directory on
//     its own target's filesystem (restorejournal.StagingDest: the state
//     directory's private directory for a file under it, the store's for
//     one beside the store), so a state directory on another filesystem
//     than the store restores, and checked against its recorded SHA-256
//     before anything is staged;
//     Config.BeforeSwap runs; then the journaled swap
//     runs in this process (restoreswap.Swapper.RestoreOffline: a pending
//     intent superseded, a failed checkpoint restore escaped, every rename
//     pre-validated, the journal finished at applied_offline). The
//     checkpoint's record turns consumed once the journal reached swapped
//     or applied_offline (DATA-6), and is released when a swap-back moved
//     its store copy away. What a refused restore staged is removed, on
//     every filesystem it staged on (restorejournal.StagingRoots): the
//     swap owns the staging directories only once it linked the intent.
//     An applied restore removes its emptied staging directories;
//   - --into copies the source into a new directory inside the scratch
//     area, the state files into <dir>.state/, modes 0700 and 0600, and
//     touches nothing else: no store lock, no swap lock, no slot read, no
//     swap, no journal, no intent; it runs beside a serving service, as
//     the service's user (R1-27's rollback check runs it that way).
//     Run as root, it would leave root-owned entries in the checkpoint
//     directory that the service cannot open or remove: a .sweep.lock
//     its sweeps stop on (storage.ErrCheckpointSweepLockForeign), a
//     scratch area and a copy; and where the checkpoint directory did not
//     exist yet, which the copy creates, the directory itself, which the
//     next upgrade boot's checkpoint (storage's takeCheckpoint) cannot
//     list or write, so that upgrade fails.
//
// Every form holds the checkpoint directory's sweep lock throughout
// (storage.Checkpoints.Lock), so a sweep or storage prune-checkpoints never
// deletes what it reads.
func RestoreOffline(ctx context.Context, c Config, req RestoreOfflineRequest) (res RestoreOfflineResult, err error) {
	if (req.Checkpoint == "") == (req.Archive == "") {
		return res, errors.New("kernel: storage restore-offline restores one source: --checkpoint <name> or --archive <file>")
	}
	if req.Archive != "" && !filepath.IsAbs(req.Archive) {
		return res, fmt.Errorf("kernel: --archive %q is not an absolute path", req.Archive)
	}
	if err := checkArchiveFiles(req); err != nil {
		return res, err
	}
	if err := storage.RefuseNotStateDirOwner(ctx, c.StateDir, "storage restore-offline"); err != nil {
		return res, err
	}
	k, err := offlineKernel(c)
	if err != nil {
		return res, err
	}
	defer func() { err = errors.Join(err, k.closeOffline(ctx)) }()
	fs := bootseam.FS(ctx)
	var sw *restoreswap.Swapper
	escape := ""
	if req.Into == "" {
		// In place only. --into takes no swap lock, on purpose: it copies
		// the source into the scratch area and never touches the live
		// store, so it runs beside a serving service, and R1-27's make
		// rollback-restore relies on that (it runs restore-offline
		// --archive --into while the service is up, to read the archive's
		// storage levels; TestRestoreOfflineIntoBesideARunningService). Do
		// not take the lock above this branch, exclusively or at all.
		if err := k.lockSwap(ctx, true); err != nil {
			return res, err
		}
		if sw, err = k.swapper(ctx); err != nil {
			return res, err
		}
		kind := restorejournal.KindArchive
		if req.Checkpoint != "" {
			kind = restorejournal.KindCheckpoint
		}
		if escape, err = sw.CheckOffline(c.StoragePath, kind); err != nil {
			return res, fmt.Errorf("kernel: %w", err)
		}
		// Under the exclusive swap lock, with the slot check passed, no
		// stager runs and no intent is about to link: what an earlier
		// restore staged and never linked an intent for (one killed before
		// Stage, or a killed escape) is found here, before this restore
		// stages anything or is refused for any later reason.
		res.Warnings = append(res.Warnings, k.sweepOrphanStaging(fs, req)...)
	}
	cps, err := storage.CheckpointsOf(storage.FSOf(fs), c.StoragePath, "", k.coreLog("storage"))
	if err != nil {
		return res, err
	}
	// The checkpoint sweeper's lock, held to the end: storage
	// prune-checkpoints (which runs while the service serves, or with it
	// stopped) and a sweep wait, so neither deletes the checkpoint this
	// reads, copies or swaps in, nor races its record update, nor drops the
	// pointer the swap sets aside.
	unlock, err := cps.Lock(ctx)
	if err != nil {
		return res, err
	}
	defer unlock()
	var cp storage.Checkpoint
	loss := true
	if req.Checkpoint != "" {
		if cp, err = latestCheckpoint(cps, req.Checkpoint, k.escapedPointer(fs, escape), bootClock(ctx)()); err != nil {
			return res, err
		}
		loss = cp.NeedsAcceptLoss()
		res.Source = fmt.Sprintf("checkpoint %s (taken %s, %s)", cp.Name, cp.TakenAt.UTC().Format(time.RFC3339), cp.Status)
	} else {
		if c.ArchiveExtract == nil {
			return res, errors.New("kernel: this app has no archive extractor; --archive is not available")
		}
		res.Source = "archive " + req.Archive
	}
	if req.Into != "" {
		return k.restoreInto(ctx, fs, cps, cp, req, res)
	}
	if loss && !req.AcceptLoss {
		return res, fmt.Errorf("%w (%s)", ErrAcceptLossRequired, res.Source)
	}
	return k.restoreInPlace(ctx, fs, sw, cps, cp, req, res)
}

// escapedPointer is where an interrupted escape of journal escape (""
// when none is in flight) left the failed store's pointer: in that
// journal's failed/ directory, beside the failed store it set aside. The
// rerun that finishes the escape reads the pointer there once the live one
// is gone. "" when there is no such file.
func (k *Kernel) escapedPointer(fs vfs.FS, escape string) string {
	if escape == "" {
		return ""
	}
	live := k.cfg.StoragePath + restorejournal.CheckpointSuffix
	moved := restorejournal.FailedDest(k.cfg.StateDir, k.cfg.StoragePath, escape, live)
	if _, err := fs.Stat(moved); err != nil {
		return ""
	}
	return moved
}

// Restore points are addressed directly. For migrations,
// latestCheckpoint is the checkpoint the store's pointer names, which must
// be name and still restorable. With no live pointer, escaped (an
// interrupted escape's copy of it, or "") is read instead.
func latestCheckpoint(cps *storage.Checkpoints, name, escaped string, now time.Time) (storage.Checkpoint, error) {
	if point, found, err := cps.Named(name); err != nil {
		return point, err
	} else if found && point.Kind == storage.RestorePointKind {
		if !point.Restorable() || !now.Before(*point.DeleteAfter) {
			return point, fmt.Errorf("kernel: restore point %s is unavailable", name)
		}
		return point, nil
	}
	cp, ok, err := cps.Latest()
	if err == nil && !ok && escaped != "" {
		cp, ok, err = cps.LatestFrom(escaped)
	}
	switch {
	case err != nil:
		return cp, err
	case !ok:
		return cp, fmt.Errorf("kernel: no upgrade attempt of this store has a checkpoint (no pointer beside the store); nothing to restore with --checkpoint")
	case cp.Name != name:
		return cp, fmt.Errorf("%w: the latest is %s, not %s", ErrNotLatestCheckpoint, cp.Name, name)
	case !cp.Restorable():
		return cp, fmt.Errorf("kernel: checkpoint %s is %s and released; its store copy is not the record's any more", cp.Name, cp.Status)
	}
	return cp, nil
}

// restoreInPlace is the "In place" row, under the swap lock RestoreOffline
// took exclusively, with sw the swapper whose slot check passed.
func (k *Kernel) restoreInPlace(ctx context.Context, fs vfs.FS, sw *restoreswap.Swapper, cps *storage.Checkpoints, cp storage.Checkpoint,
	req RestoreOfflineRequest, res RestoreOfflineResult) (RestoreOfflineResult, error) {
	dbPath := k.cfg.StoragePath
	// What this restore records for the next identity boot, as facts: W1 the
	// location file, W2 the store being replaced (read below), W3 the store
	// being placed (read by stageSource).
	ev := &restorejournal.Evidence{DBPath: filepath.Clean(dbPath), LocationFile: k.locationWitness(fs)}
	// The live store's install ID, read before the lock (the open takes it).
	var installID string
	if o, err := k.liveStore(ctx); err != nil {
		k.log.Warn("kernel: the live store does not open read-only; restoring without its install ID", "path", dbPath, "err", err)
		// No store at the path is absent; a store that would not open is not.
		ev.OutgoingStore = restorejournal.WitnessUnreadable
		if errors.Is(err, storage.ErrNoStore) {
			ev.OutgoingStore = restorejournal.WitnessAbsent
		}
	} else {
		installID = o.InstallID()
		ev.OutgoingInstallID, ev.OutgoingStore = installID, servingWitness(ctx, o)
		// Read-only, so nothing is lost; the lock it held is released
		// either way before refuseHeldStore takes it.
		if cerr := o.Close(); cerr != nil {
			k.log.Warn("kernel: closing the read-only store", "path", dbPath, "err", cerr)
		}
	}
	if cp.Name != "" && installID != "" && cp.InstallID != "" && cp.InstallID != installID {
		return res, fmt.Errorf("kernel: checkpoint %s is of install %s, not the live store's %s", cp.Name, cp.InstallID, installID)
	}
	if err := refuseHeldStore(fs, dbPath); err != nil {
		return res, err
	}
	id := restorejournal.NewID(bootClock(ctx)())
	// Every private directory this restore stages into, one per filesystem
	// its targets lie on (restorejournal.StagingDest): the id is fresh, so
	// until Stage links the intent each holds only what this restore staged.
	roots := restorejournal.StagingRoots(k.cfg.StateDir, dbPath, id, k.stagedTargets(cp, req))
	removeStaging := func() error {
		var errs []error
		for _, r := range roots {
			errs = append(errs, removeIfExists(fs, r))
		}
		return errors.Join(errs...)
	}
	src, warns, err := k.stageSource(ctx, fs, cp, req, id, ev)
	if err != nil {
		return res, errors.Join(err, removeStaging())
	}
	src.Evidence = ev
	res.Warnings = append(res.Warnings, warns...)
	if src.InstallID == "" {
		src.InstallID = installID
	}
	// "Loss": the source's time, before anything moves.
	k.log.Warn("kernel: restoring; every write made since the source was taken is discarded", "source", res.Source, "id", id)
	if f := k.cfg.BeforeSwap; f != nil {
		if err := f(dbPath); err != nil {
			return res, errors.Join(fmt.Errorf("kernel: before the restore swaps: %w", err), removeStaging())
		}
	}
	r, rerr := sw.RestoreOffline(ctx, dbPath, req.RequestedBy, src)
	res.ID, res.Escaped, res.Superseded = r.ID, r.Escaped, r.Superseded
	res.Warnings = append(res.Warnings, r.Warnings...)
	switch {
	case !r.Linked && (rerr != nil || r.Escaped):
		// Refused before Stage linked the intent, or an escape, which
		// journals no staging path: what this restore staged is its own,
		// copies the swap no longer needs.
		rerr = errors.Join(rerr, removeStaging())
	case rerr == nil:
		// Applied: step d placed every staged item, so the staging leaves
		// hold empty directories only, which would otherwise stay behind
		// in the state directory after each restore.
		for _, r := range roots {
			if err := removeEmptyStaging(fs, r); err != nil {
				res.Warnings = append(res.Warnings, fmt.Sprintf("the restore's empty staging directory under %s was not removed: %v", r, err))
			}
		}
	}
	if cp.Name != "" {
		res.Warnings = append(res.Warnings, k.settleCheckpoint(ctx, fs, cps, cp, r)...)
	}
	return res, rerr
}

// stagedTargets is every live path the restore stages a file for: each
// state file the checkpoint holds, or each file --keyring and --gap-fill
// bring back with an archive.
func (k *Kernel) stagedTargets(cp storage.Checkpoint, req RestoreOfflineRequest) []string {
	var out []string
	if cp.Name != "" {
		for _, f := range cp.StateFiles {
			out = append(out, f.Path)
		}
		return out
	}
	for _, f := range k.archiveFiles(req) {
		out = append(out, f.to)
	}
	return out
}

// removeEmptyStaging removes root's staging/ leaf when it holds no file,
// then root when that left it empty. A file left in it is kept, as is
// root's other content (previous/, the only undo).
func removeEmptyStaging(fs vfs.FS, root string) error {
	leaf := filepath.Join(root, "staging")
	if empty, err := holdsNoFile(fs, leaf); err != nil || !empty {
		if errors.Is(err, os.ErrNotExist) {
			err = nil
		}
		return err
	}
	if err := fs.RemoveAll(leaf); err != nil {
		return err
	}
	if names, err := fs.List(root); err == nil && len(names) == 0 {
		return fs.Remove(root)
	}
	return nil
}

// holdsNoFile reports a directory tree with directories only.
func holdsNoFile(fs vfs.FS, dir string) (bool, error) {
	fi, err := fs.Stat(dir)
	if err != nil {
		return false, err
	}
	if !fi.IsDir() {
		return false, nil
	}
	names, err := fs.List(dir)
	if err != nil {
		return false, err
	}
	for _, n := range names {
		if ok, err := holdsNoFile(fs, filepath.Join(dir, n)); err != nil || !ok {
			return false, err
		}
	}
	return true, nil
}

// stageSource builds the swap's source: a checkpoint's store copy in place,
// or an archive extracted into StagingDir/db and opened read-only, with each
// state file staged at its restorejournal.StagingDest, on its target's own
// filesystem (a checkpoint's checked against its SHA-256).
func (k *Kernel) stageSource(ctx context.Context, fs vfs.FS, cp storage.Checkpoint, req RestoreOfflineRequest,
	id string, ev *restorejournal.Evidence) (src restoreswap.OfflineSource, warnings []string, err error) {
	src = restoreswap.OfflineSource{ID: id}
	dbPath := k.cfg.StoragePath
	if cp.Name != "" {
		// The checkpoint's store copy opens with this build's guard, as an
		// extracted archive does, unless it is gone: an interrupted escape
		// already placed it (the rerun finishes that escape), and otherwise
		// the swap refuses a missing source.
		// A checkpoint's record states its journal seq, so the seq is recorded
		// (0 is a reading: a store whose journal was new).
		ev.SourceJournalSeq = &cp.JournalSeq
		// The store copy is read when it is there; when it is gone, a rerun of
		// an interrupted escape has placed it and does not read it again, so the
		// incoming store is unreadable.
		ev.IncomingStore = restorejournal.WitnessUnreadable
		if _, err := fs.Stat(cp.Store()); err == nil {
			read, err := k.verifyStore(ctx, cp.Store())
			if err != nil {
				return src, nil, err
			}
			read.record(ev)
		} else if !errors.Is(err, os.ErrNotExist) {
			return src, nil, fmt.Errorf("kernel: checkpoint %s: %w", cp.Name, err)
		}
		src.Kind, src.Store, src.HooksOwed, src.InstallID = restorejournal.KindCheckpoint, cp.Store(), cp.HooksOwed, cp.InstallID
		for _, f := range cp.StateFiles {
			staged := restorejournal.StagingDest(k.cfg.StateDir, dbPath, id, f.Path, f.Label)
			if err := mkdirStaging(fs, filepath.Dir(staged)); err != nil {
				return src, nil, err
			}
			if err := copyVerified(fs, cp.StateCopy(f.Label), staged, f.SHA256); err != nil {
				return src, nil, err
			}
			src.StateFiles = append(src.StateFiles, restorejournal.Target{From: staged, To: f.Path})
		}
		return src, nil, nil
	}
	store := filepath.Join(restorejournal.StagingDir(dbPath, id), "db")
	if err := mkdirStaging(fs, store); err != nil {
		return src, nil, err
	}
	archiveID, err := k.cfg.ArchiveExtract(ctx, req.Archive, store)
	if err != nil {
		return src, nil, fmt.Errorf("kernel: extract %s: %w", req.Archive, err)
	}
	read, err := k.verifyStore(ctx, store)
	if err != nil {
		return src, nil, err
	}
	read.record(ev)
	// An archive restored offline states no journal seq and no audit
	// high-water: the R1 extractor returns only the archive's ID, so they stay
	// not recorded (nil).
	ev.ArchiveID = archiveID
	src.Kind, src.Store, src.ArchiveID = restorejournal.KindArchive, store, archiveID
	files, warnings := k.archiveStateFiles(archiveID, req)
	for _, f := range files {
		staged := restorejournal.StagingDest(k.cfg.StateDir, dbPath, id, f.to, f.label)
		if err := mkdirStaging(fs, filepath.Dir(staged)); err != nil {
			return src, nil, err
		}
		if err := copyOperatorFile(fs, f.from, staged, f.max, f.private); err != nil {
			return src, nil, err
		}
		src.StateFiles = append(src.StateFiles, restorejournal.Target{From: staged, To: f.to})
	}
	return src, warnings, nil
}

// verifyStore opens a source store (an extracted archive, a checkpoint's
// store copy) read-only with this build's guard and claims, and closes it
// (05-backup's VerifyOpen, R1's form): a store this build cannot open is
// never swapped in.
func (k *Kernel) verifyStore(ctx context.Context, path string) (incomingRead, error) {
	var read incomingRead
	opts, err := k.storageOptions(ctx)
	if err != nil {
		return read, err
	}
	opts.Path, opts.ReadOnly, opts.MustExist, opts.StateFiles = path, true, true, nil
	o, err := storage.Open(ctx, opts)
	if err != nil {
		return read, fmt.Errorf("kernel: the source store %s does not open: %w", path, err)
	}
	// W3, read before the Close: the store the restore places.
	read.witness, read.installID = servingWitness(ctx, o), o.InstallID()
	if g, st := o.WitnessGeneration(ctx); st == storage.WitnessSeen {
		read.generation = &g
	}
	return read, o.Close()
}

// incomingRead is what verifyStore read of the store a restore places: W3 and
// the facts read beside it.
type incomingRead struct {
	witness    restorejournal.Witness
	installID  string
	generation *uint64
}

// record puts the read into ev.
func (r incomingRead) record(ev *restorejournal.Evidence) {
	ev.IncomingStore, ev.IncomingInstallID, ev.PlacedGeneration = r.witness, r.installID, r.generation
}

// servingWitness is the presence of what a serving boot of the identity build
// leaves in a store, read on o (opened read-only, before Prepare): seen if
// c/backup/served_boot, c/backup/journal_head or any row of c/auth/ is there;
// else unreadable if any of the three could not be read (a build that does not
// declare those owners reads all three so); else absent. The reads are
// presence only: no value of either keyspace is returned.
func servingWitness(ctx context.Context, o *storage.Opened) restorejournal.Witness {
	servedBoot, head := journal.RestoreWitnessKeys()
	unreadable := false
	for _, st := range o.ReadWitnesses(ctx, servedBoot, head, authstore.AccountsWitnessKey()) {
		switch st {
		case storage.WitnessSeen:
			return restorejournal.WitnessSeen
		case storage.WitnessAbsent:
		default:
			unreadable = true
		}
	}
	if unreadable {
		return restorejournal.WitnessUnreadable
	}
	return restorejournal.WitnessAbsent
}

// locationWitness is W1: whether <state_dir>/backup.location.json exists. A
// stat error other than not-exist is unreadable.
func (k *Kernel) locationWitness(fs vfs.FS) restorejournal.Witness {
	switch _, err := fs.Stat(filepath.Join(k.cfg.StateDir, journal.LocationFile)); {
	case err == nil:
		return restorejournal.WitnessSeen
	case errors.Is(err, os.ErrNotExist):
		return restorejournal.WitnessAbsent
	}
	return restorejournal.WitnessUnreadable
}

// settleCheckpoint writes the checkpoint record's edge (05-storage
// §5S.3.16 machine 3): consumed once this restore's journal reached swapped
// or applied_offline (an escape: applied_offline), released when a
// swap-back moved the store copy away. A record write that fails is a
// warning: the swap's outcome stands, and the record names a copy no later
// attempt can reuse (the store generation differs after any swap).
func (k *Kernel) settleCheckpoint(ctx context.Context, fs vfs.FS, cps *storage.Checkpoints, cp storage.Checkpoint, r restoreswap.OfflineResult) []string {
	if r.ID == "" {
		return nil
	}
	recs, err := restoreswap.ReadJournal(fs, k.cfg.StateDir, r.ID)
	if err != nil {
		return []string{fmt.Sprintf("the journal %s could not be read to settle checkpoint %s: %v", r.ID, cp.Name, err)}
	}
	var swapped, back bool
	for _, rec := range recs {
		switch rec.Step {
		case restoreswap.StepSwapped:
			swapped = !r.Escaped
		case restoreswap.StepAppliedOffline:
			swapped = true
		case restoreswap.StepSwappedBack:
			back = true
		}
	}
	now := bootClock(ctx)()
	var werr error
	switch {
	case swapped && !back:
		werr = cps.Consume(cp.Name, now)
	case back && !r.Escaped:
		if _, err := fs.Stat(cp.Store()); errors.Is(err, os.ErrNotExist) {
			werr = cps.Release(cp.Name, now)
		}
	}
	if werr != nil {
		k.log.Error("kernel: checkpoint record not updated after the restore", "name", cp.Name, "err", werr)
		return []string{fmt.Sprintf("checkpoint record %s was not updated: %v", cp.Name, werr)}
	}
	return nil
}

// restoreInto is the "Into an empty path" row.
func (k *Kernel) restoreInto(ctx context.Context, fs vfs.FS, cps *storage.Checkpoints, cp storage.Checkpoint,
	req RestoreOfflineRequest, res RestoreOfflineResult) (_ RestoreOfflineResult, err error) {
	into, scratch := filepath.Clean(req.Into), cps.Scratch()
	if !filepath.IsAbs(into) || into == scratch || !restorejournal.InTree(into, scratch) {
		return res, fmt.Errorf("kernel: --into %s must be a new directory inside the scratch area %s", req.Into, scratch)
	}
	state := into + ".state"
	for _, p := range []string{into, state} {
		if _, err := fs.Stat(p); err == nil {
			return res, fmt.Errorf("kernel: --into: %s already exists", p)
		} else if !errors.Is(err, os.ErrNotExist) {
			return res, err
		}
	}
	for d := filepath.Dir(into); restorejournal.InTree(d, cps.Dir()); d = filepath.Dir(d) {
		if err := mkdirPrivate(fs, d); err != nil {
			return res, err
		}
		if d == cps.Dir() {
			break
		}
	}
	sidecars := k.intoSidecars(into)
	defer func() {
		if err != nil {
			err = errors.Join(err, removeIfExists(fs, into), removeIfExists(fs, state))
			for _, p := range sidecars {
				err = errors.Join(err, removeIfExists(fs, p))
			}
		}
	}()
	if cp.Name != "" {
		ok, err := vfs.Clone(fs, fs, cp.Store(), into, vfs.CloneSync)
		if err != nil {
			return res, fmt.Errorf("kernel: copy checkpoint %s: %w", cp.Name, err)
		}
		if !ok {
			return res, fmt.Errorf("kernel: checkpoint %s has no store copy at %s", cp.Name, cp.Store())
		}
		if err := mkdirPrivate(fs, state); err != nil {
			return res, err
		}
		for _, f := range cp.StateFiles {
			if err := copyVerified(fs, cp.StateCopy(f.Label), filepath.Join(state, f.Label), f.SHA256); err != nil {
				return res, err
			}
		}
	} else {
		if err := mkdirPrivate(fs, into); err != nil {
			return res, err
		}
		archiveID, err := k.cfg.ArchiveExtract(ctx, req.Archive, into)
		if err != nil {
			return res, fmt.Errorf("kernel: extract %s: %w", req.Archive, err)
		}
		if err := mkdirPrivate(fs, state); err != nil {
			return res, err
		}
		// The files an archive does not carry, beside the copy as a
		// checkpoint's state files are: <into>.state/<label>.
		files, warnings := k.archiveStateFiles(archiveID, req)
		for _, f := range files {
			if err := copyOperatorFile(fs, f.from, filepath.Join(state, f.label), f.max, f.private); err != nil {
				return res, err
			}
		}
		res.Warnings = append(res.Warnings, warnings...)
	}
	if err := chmodTree(fs, into); err != nil {
		return res, err
	}
	// The copy's own sidecars, from its own stamps: <into>.storage-levels
	// and each legacy projection sidecar beside it, never the live store's.
	// make rollback-restore reads an archive's levels from them before it
	// touches anything (05-storage §5S.3.12 row make rollback-restore: the
	// levels read from the archived store itself), and the rehearsal boot of
	// the copy finds sidecars that already describe it.
	if err := storage.RewriteSidecars(ctx, fs, into, k.storageOwners()); err != nil {
		return res, fmt.Errorf("kernel: --into: sidecars of the copy: %w", err)
	}
	res.Into, res.IntoState = into, state
	res.Warnings = append(res.Warnings, fmt.Sprintf("the copy at %s holds the store's secrets and sign-in tokens: delete it after the rehearsal (the checkpoint sweeper deletes it 7 days after its last change)", into))
	return res, nil
}

// intoSidecars is every sidecar path RewriteSidecars writes beside an
// --into copy: the level sidecar and each owner's legacy projection.
func (k *Kernel) intoSidecars(into string) []string {
	out := []string{into + restorejournal.LevelsSuffix}
	for _, o := range k.storageOwners() {
		if g := o.Spec.LegacyGuard; g != nil && g.SidecarSuffix != "" {
			out = append(out, into+g.SidecarSuffix)
		}
	}
	return out
}

// mkdirPrivate creates dir (and any missing parent) and makes dir mode 0700.
func mkdirPrivate(fs vfs.FS, dir string) error {
	if err := fs.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("kernel: create %s: %w", dir, err)
	}
	return restorejournal.ChmodFS(fs, dir, 0o700)
}

// mkdirStaging creates dir, a directory inside a restore's private
// .mediacore-restore/<id>/ (restorejournal.StagingDest, StagingDir), and
// its missing parents, mode 0700 at every level from the .mediacore-restore
// element down, and fsyncs every level from the directory that holds that
// element (restorejournal.MkdirAllSynced, the swap's own durableRoot rule).
// Once step c set a live state file aside, step d renames the staged copy
// onto it; a copy whose directory chain a power loss dropped is gone, step
// d's rename finds neither name and moves nothing, and the restore would
// finish with the state file missing.
func mkdirStaging(fs vfs.FS, dir string) error {
	dir = filepath.Clean(dir)
	aside := ""
	for d := dir; filepath.Dir(d) != d; d = filepath.Dir(d) {
		if filepath.Base(d) == restorejournal.AsideDirName {
			aside = d
			break
		}
	}
	if aside == "" {
		return fmt.Errorf("kernel: %s is not inside a restore's %s directory", dir, restorejournal.AsideDirName)
	}
	if err := restorejournal.MkdirAllSynced(fs, filepath.Dir(aside), dir); err != nil {
		return fmt.Errorf("kernel: create %s: %w", dir, err)
	}
	for d := dir; ; d = filepath.Dir(d) {
		if err := restorejournal.ChmodFS(fs, d, 0o700); err != nil {
			return err
		}
		if d == aside {
			return nil
		}
	}
}

// chmodTree makes every directory under root 0700 and every file 0600
// (05-storage §5S.3.12 "Scratch copies").
func chmodTree(fs vfs.FS, root string) error {
	fi, err := fs.Stat(root)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return restorejournal.ChmodFS(fs, root, 0o600)
	}
	if err := restorejournal.ChmodFS(fs, root, 0o700); err != nil {
		return err
	}
	names, err := fs.List(root)
	if err != nil {
		return err
	}
	for _, n := range names {
		if err := chmodTree(fs, filepath.Join(root, n)); err != nil {
			return err
		}
	}
	return nil
}

// copyVerified copies a checkpoint's state file to dst, mode 0600, synced,
// and refuses a copy whose SHA-256 is not the record's (removing it).
func copyVerified(fs vfs.FS, src, dst, want string) (err error) {
	if want == "" {
		return fmt.Errorf("kernel: the checkpoint record lists no SHA-256 for %s", src)
	}
	in, err := fs.Open(src)
	if err != nil {
		return fmt.Errorf("kernel: state file copy %s: %w", src, err)
	}
	defer func() { _ = in.Close() }() // read side
	// 0600 from the moment it exists (createPrivate), not only once the
	// copy is verified: a state file's copy (the encryption key among them)
	// that a kill leaves for sweepOrphanStaging is never readable by
	// another user meanwhile.
	out, err := createPrivate(fs, dst)
	if err != nil {
		return fmt.Errorf("kernel: stage %s: %w", dst, err)
	}
	h := sha256.New()
	_, cerr := io.Copy(io.MultiWriter(out, h), in)
	if err := errors.Join(cerr, out.Sync(), out.Close()); err != nil {
		return errors.Join(fmt.Errorf("kernel: stage %s: %w", dst, err), removeIfExists(fs, dst))
	}
	if got := hex.EncodeToString(h.Sum(nil)); !strings.EqualFold(got, want) {
		return errors.Join(fmt.Errorf("kernel: state file copy %s has SHA-256 %s; the checkpoint record says %s", src, got, want),
			removeIfExists(fs, dst))
	}
	if err := restorejournal.ChmodFS(fs, dst, 0o600); err != nil {
		return err
	}
	d, err := fs.OpenDir(filepath.Dir(dst))
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

// removeIfExists removes path and everything under it; a path that is gone
// is success.
func removeIfExists(fs vfs.FS, path string) error {
	if _, err := fs.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return fs.RemoveAll(path)
}

// generationBeforeOpen is the generation (c/storage/epoch) the store at the
// kernel's path holds BEFORE this boot opens it, read as verifyStore reads a
// source: read-only and unprepared, so the boot's own bump of the generation
// (a store that moved to a new directory runs one above its record) has not
// happened. It is how the identity boot tells the store an offline restore
// placed (its journal recorded that generation: restorejournal.Evidence.
// PlacedGeneration) from any other store, and the boot that first runs its hooks
// from the ones after. The boolean is false when the generation could not be
// read (no store, an open error, no record), which proves nothing.
//
// It runs only when a restore journal is open (restoreswap.RestoreSummary.Open),
// so a boot with none opens the store once.
func (k *Kernel) generationBeforeOpen(ctx context.Context) (uint64, bool) {
	opts, err := k.storageOptions(ctx)
	if err != nil {
		k.coreLog("restoreswap").Warn("kernel: the store's generation before this boot could not be prepared to read", "err", err)
		return 0, false
	}
	opts.ReadOnly, opts.MustExist, opts.StateFiles = true, true, nil
	o, err := storage.Open(ctx, opts)
	if err != nil {
		k.coreLog("restoreswap").Warn("kernel: the store's generation before this boot could not be read", "err", err)
		return 0, false
	}
	g, st := o.WitnessGeneration(ctx)
	if err := o.Close(); err != nil {
		k.coreLog("restoreswap").Warn("kernel: the store read for its generation did not close cleanly", "err", err)
	}
	return g, st == storage.WitnessSeen
}
