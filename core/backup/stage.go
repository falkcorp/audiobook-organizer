// file: core/backup/stage.go
// guid: a9c2e5f1-3d70-4b84-8f6a-2e1d9b7c4a03

package backup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/falkcorp/mediacore/backup/journal"
	"github.com/falkcorp/mediacore/internal/backuparchive"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/restorejournal"
)

// ErrNoUndoPoint: no applied restore has a kept previous/ to go back to.
var ErrNoUndoPoint = errors.New("backup: there is no restore to undo")

// WarnGapFill is what a staged legacy-abo/0 restore warns (05-config §1.12.2,
// DATA-15): HEAD filled stored-empty fields from the config.yaml beside the
// database, which the migration reads from the restored host.
const WarnGapFill = "this archive predates the config cutover: every setting HEAD filled from the config.yaml beside the database migrates empty unless that file is installed beside the restored database before the next start"

const intentTTLDefault = 24 * time.Hour

func (s *Svc) actor(ctx context.Context) string {
	if s.o.Actor != nil {
		if a := s.o.Actor(ctx); a != "" {
			return a
		}
	}
	return "unknown"
}

// outgoingSeq is the live store's committed journal head seq, which the intent
// carries into the `staged` record's Seq (05-backup §5B.3.4 step 8, DATA2-25):
// read through Markers, as Create reads its boundaries, before the intent exists,
// so a failed read leaves nothing staged.
func (s *Svc) outgoingSeq(ctx context.Context) (uint64, error) {
	b, err := s.o.Markers.Read(ctx)
	if err != nil {
		return 0, fmt.Errorf("backup: read the journal head for the staged record: %w", err)
	}
	return b.JournalSeq, nil
}

func (s *Svc) probe() restorejournal.Probe {
	if s.o.Probe != nil {
		return s.o.Probe
	}
	return restorejournal.OSProbe()
}

// slot reads the one swap slot without acting on it: the pending intent, if
// any, and the in-flight ids. An unreadable pending file counts as taken.
func (s *Svc) slot() (pending *restorejournal.Intent, taken bool, inflight []string, err error) {
	pp := restorejournal.PendingPath(s.o.StateDir)
	if _, err := os.Lstat(pp); err == nil {
		taken = true
		if b, err := readBounded(pp, 1<<20); err == nil {
			var in restorejournal.Intent
			if json.Unmarshal(b, &in) == nil {
				pending = &in
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, false, nil, err
	}
	ents, err := os.ReadDir(restorejournal.Dir(s.o.StateDir))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, false, nil, err
	}
	for _, e := range ents {
		if e.IsDir() {
			if _, err := os.Lstat(filepath.Join(restorejournal.Dir(s.o.StateDir), e.Name(), "inflight.json")); err == nil {
				inflight = append(inflight, e.Name())
				taken = true
			}
		}
	}
	return pending, taken, inflight, nil
}

// StageRestore is the API phase of a restore, §5B.3.4 steps 1-9. It writes
// only under <db parent>/.mediacore-restore/<id>/ and <state_dir>/restore/;
// the live store is never opened for writing (TestRestoreNeverWritesLiveStore).
//
// Once the archive is found, every refusal counts once as a rejected restore
// (mediacore_backup_restore_total{stage="rejected"}), and the core.restore.stage
// audit record is written only after every check that can refuse the archive,
// immediately before step 8's create: a refused restore leaves a rejected
// count, never a bare stage record. If the create itself refuses after the
// record is written, a second core.restore.stage record with outcome
// "rejected" says so (auditRefused).
func (s *Svc) StageRestore(ctx context.Context, id ArchiveID, o RestoreOptions) (pr PendingRestore, err error) {
	return s.stageRestore(ctx, id, "", o)
}

// StageRestoreFromPoint stages a local snapshot through the same swap slot as an archive.
func (s *Svc) StageRestoreFromPoint(ctx context.Context, name string, o RestoreOptions) (PendingRestore, error) {
	if !RestoreProofFrom(ctx).Admin {
		return PendingRestore{}, ErrRestoreNotAuthorized
	}
	if name == "" {
		return PendingRestore{}, storage.ErrCheckpointGone
	}
	return s.stageRestore(ctx, "", name, o)
}

func (s *Svc) stageRestore(ctx context.Context, id ArchiveID, point string, o RestoreOptions) (pr PendingRestore, err error) {
	if err := authorizeRestore(ctx, o); err != nil {
		s.o.Metrics.Restore(ctx, "rejected", o.Foreign)
		return PendingRestore{}, err
	}
	// A caller that asked for a BeforeStageFunc gets it or nothing: a Stager
	// that cannot run one would stage the restore without what the caller
	// needs done first (books' clean-stop marker), so refuse before anything
	// is read.
	if BeforeStageFrom(ctx) != nil && !s.hooked {
		s.o.Metrics.Restore(ctx, "rejected", o.Foreign)
		return PendingRestore{}, ErrBeforeStageUnsupported
	}
	release, err := s.acquire()
	if err != nil {
		return PendingRestore{}, err
	}
	defer release()
	// 1. The early refusal; Stage's atomic create is the one that decides.
	if _, taken, _, err := s.slot(); err != nil {
		return PendingRestore{}, err
	} else if taken {
		return PendingRestore{}, restorejournal.ErrSwapPending
	}
	if point != "" {
		defer func() {
			if err != nil {
				s.o.Metrics.Restore(ctx, "rejected", false)
			}
		}()
		return s.stageSource(ctx, restorejournal.Intent{Kind: restorejournal.KindCheckpoint, PointName: point}, o, false, nil, nil, nil)
	}
	f, err := s.find(ctx, id)
	if err != nil {
		return PendingRestore{}, err
	}
	// foreign is the provenance the rejected count carries: the caller's flag
	// until step 3 reads the archive's own.
	foreign := o.Foreign
	defer func() {
		if err != nil {
			s.o.Metrics.Restore(ctx, "rejected", foreign)
		}
	}()
	// 2. Verify. verified is the archive file's digest the verification vouched
	// for; whatever staging extracts must still have it (extractCore,
	// extractLegacy).
	verified, err := s.verifyForRestore(ctx, f, o)
	if err != nil {
		return PendingRestore{}, err
	}
	// 3. Provenance, from the archive's own manifest, never a sidecar.
	var (
		man  *Manifest
		open *openedArchive
	)
	if f.Format == FormatMediacore {
		if open, err = openArchive(f.Path, s.limits()); err != nil {
			return PendingRestore{}, err
		}
		defer s.closeRead("the archive being staged", open)
		man = open.Manifest
		// The path is opened again here, so the file may no longer be the
		// archive the catalogue found under id: it must name itself id. This is
		// what holds an own archive (whose MAC covers the ID) to the one selected
		// when step 2 read no digest; the digest binds the rest (extractCore).
		if man.ArchiveID != id {
			return PendingRestore{}, fmt.Errorf("%w: %w: the file at the selected archive's path is another archive", ErrManifest, backuparchive.ErrChanged)
		}
	}
	class := PreProvenance
	if man != nil {
		live := ""
		if s.o.Store != nil {
			live = s.o.Store.InstallID()
		}
		class = Classify(man, s.o.Keyring, live)
	}
	if class != Own && !o.Foreign {
		return PendingRestore{}, fmt.Errorf("%w (%s)", ErrForeignArchive, class)
	}
	foreign = class != Own
	// 4. Compatibility, before anything is extracted.
	var warnings []string
	if man != nil {
		if warnings, err = s.compat(man); err != nil {
			return PendingRestore{}, err
		}
	} else {
		warnings = append(warnings, WarnGapFill)
	}
	return s.stageSource(ctx, restorejournal.Intent{Kind: restorejournal.KindArchive, ArchiveID: string(id)}, o, foreign, warnings, man, func(staging string) (string, error) {
		if man != nil {
			return s.extractCore(ctx, open, staging, verified)
		}
		return s.extractLegacy(ctx, f.Path, staging, verified)
	})
}

func (s *Svc) stageSource(ctx context.Context, in restorejournal.Intent, o RestoreOptions, foreign bool, warnings []string, man *Manifest, extract func(string) (string, error)) (pr PendingRestore, err error) {
	// 6/7. Populate staging on the database's filesystem.
	now := s.o.now().UTC()
	rid := restorejournal.NewID(now)
	staging := restorejournal.StagingDir(s.o.DBPath, rid)
	cleanup := func() {
		_ = os.RemoveAll(filepath.Dir(staging))
		_ = os.RemoveAll(restorejournal.JournalDir(s.o.StateDir, rid))
	}
	staged := false
	defer func() {
		if !staged {
			cleanup()
		}
	}()
	if err := mkdirPrivate(staging); err != nil {
		return PendingRestore{}, err
	}
	if err := s.sameDevice(filepath.Dir(staging)); err != nil {
		return PendingRestore{}, err
	}
	if in.Kind == restorejournal.KindCheckpoint {
		err = s.linkPoint(ctx, &in, staging)
	} else {
		in.ManifestSHA256, err = extract(staging)
	}
	if err != nil {
		return PendingRestore{}, err
	}
	// 5. Secrets: open the staged checkpoint read-only.
	if s.o.Inspector == nil {
		return PendingRestore{}, errors.New("backup: restore needs an Inspector")
	}
	var info StoreInfo
	dbDir := filepath.Join(staging, "db")
	if si, ok := s.o.Inspector.(*StorageInspector); ok && in.Kind == restorejournal.KindCheckpoint {
		info, err = si.inspect(ctx, dbDir, false)
	} else {
		info, err = s.o.Inspector.Inspect(ctx, dbDir)
	}
	if err != nil {
		return PendingRestore{}, openRefusal("the staged store does not open", err)
	}
	if in.Kind == restorejournal.KindCheckpoint && info.InstallID != s.o.Store.InstallID() {
		return PendingRestore{}, ErrForeignArchive
	}
	w, err := s.checkSecrets(info, o)
	if err != nil {
		return PendingRestore{}, err
	}
	warnings = append(warnings, w...)
	// 6. The config file and boot record: placed only when asked, whole and
	// passing the rename pre-check; otherwise left for the operator.
	targets := []restorejournal.Target{{From: filepath.Join(staging, "db"), To: s.o.DBPath}}
	cfgTargets, cfgCopies, w, err := s.configTargets(staging, rid, man, o)
	if err != nil {
		return PendingRestore{}, err
	}
	targets, warnings = append(targets, cfgTargets...), append(warnings, w...)
	// 8. Create the intent in the one slot.
	ttl := s.o.settings().IntentTTL
	if ttl <= 0 {
		ttl = intentTTLDefault
	}
	install := ""
	if s.o.Store != nil {
		install = s.o.Store.InstallID()
	}
	actor := s.actor(ctx)
	outgoing, err := s.outgoingSeq(ctx)
	if err != nil {
		return PendingRestore{}, err
	}
	in.ID, in.DBPath, in.Targets = rid, s.o.DBPath, targets
	in.StagedByBuild, in.ExpiresAt, in.RequestedBy, in.RequestedAt = s.o.BuildID, now.Add(ttl), actor, now
	in.Staging, in.InstallID, in.OutgoingSeq = staging, install, outgoing
	if s.o.Stager == nil {
		return PendingRestore{}, errors.New("backup: restore needs a Stager")
	}
	// The audit record (§5B.3.4 step 3's core.restore.stage), after every check
	// that can refuse the archive and before the create it records: a failed
	// write fails the call, so no intent exists without its record.
	fields := map[string]string{"foreign": fmt.Sprint(foreign), "archive": in.ArchiveID}
	if in.PointName != "" {
		fields = map[string]string{"kind": "checkpoint", "point": in.PointName}
	}
	if s.o.Audit != nil {
		if err := s.o.Audit(ctx, "core.restore.stage", fields); err != nil {
			return PendingRestore{}, fmt.Errorf("backup: audit: %w", err)
		}
	}
	if err := s.o.Stager.Stage(ctx, in); err != nil {
		s.auditRefused(ctx, fields, err)
		return PendingRestore{}, err
	}
	staged = true
	// The operator's copies go into restore/<id>/ only now: Stage refuses an
	// intent whose restore/<id> already exists, so a copy written before it
	// refused every restore of an archive carrying the config file.
	warnings = append(warnings, s.keepConfigCopies(rid, cfgCopies)...)
	if err := s.writeStageNote(rid, stageNote{ArchiveID: ArchiveID(in.ArchiveID), Foreign: foreign, Warnings: warnings}); err != nil {
		s.o.log().Warn("backup: could not write the stage note; the archive is not floor-protected", "error", err)
		warnings = append(warnings, "the archive is not protected from retention while this restore is pending")
	}
	s.o.Metrics.Restore(ctx, "staged", foreign)
	pr = pendingOf(in, warnings)
	// 9. Restart, when asked. The restore is staged either way.
	if o.Restart && s.o.Restart != nil {
		if err := s.o.Restart(ctx); err != nil {
			pr.Warnings = append(pr.Warnings, s.restartWarning(err))
		}
	}
	return pr, nil
}

// auditRefused records that a restore whose core.restore.stage record was
// already written did not stage after all: the same action again with outcome
// "rejected" and a fixed reason code (never the error's text, which can name a
// path), so the ledger never shows a refused restore as a bare stage record. It
// is written with ctx's values but not its cancellation (a cancelled request's
// refusal is still a refusal), and a failure to write it is logged: the
// refusal itself is the caller's answer.
func (s *Svc) auditRefused(ctx context.Context, fields map[string]string, cause error) {
	if s.o.Audit == nil {
		return
	}
	rec := maps.Clone(fields)
	rec["outcome"], rec["reason"] = "rejected", stageRefusal(cause)
	if err := s.o.Audit(context.WithoutCancel(ctx), "core.restore.stage", rec); err != nil {
		s.o.log().Warn("backup: could not record a refused restore", "reason", rec["reason"], "error", err)
	}
}

// stageRefusal is the reason code of a create that refused after its audit
// record was written.
func stageRefusal(err error) string {
	switch {
	case errors.Is(err, restorejournal.ErrSwapPending):
		return "swap_pending"
	case errors.Is(err, restorejournal.ErrRenameRefused):
		return "rename_refused"
	default:
		return "stage_failed"
	}
}

// restartWarning is the warning for a failed restart request. The error's text
// is the operator's (it can name a unit, a socket or a process), so it goes to
// the log and the warning, which reaches API bodies, stays fixed.
func (s *Svc) restartWarning(err error) string {
	s.o.log().Warn("backup: the restart request failed; the restore stays staged", "error", err)
	return "the restart request failed; the restore is staged and applies at the next start"
}

func pendingOf(in restorejournal.Intent, warnings []string) PendingRestore {
	k := journal.KindArchive
	if in.Kind == restorejournal.KindRevert {
		k = journal.KindRevert
	} else if in.Kind == restorejournal.KindCheckpoint {
		k = journal.KindCheckpoint
	}
	return PendingRestore{
		ArchiveID: ArchiveID(in.ArchiveID), Kind: k, StagedAt: in.RequestedAt, StagedByBuild: in.StagedByBuild,
		ExpiresAt: in.ExpiresAt, RequestedBy: in.RequestedBy, Warnings: warnings,
	}
}

// verifyForRestore is step 2: at the requested level (default open). A level
// below open, and an archive with no checksum sidecar, need AllowWeakVerify.
// It returns the archive file's SHA-256 the verification vouched for (verify.go
// runVerify): "" only for a checksum-level verification of an archive with no
// sidecar under AllowWeakVerify, which reads no digest at all.
func (s *Svc) verifyForRestore(ctx context.Context, f found, o RestoreOptions) (string, error) {
	level := o.Verify
	if level == VerifyInvalid {
		level = VerifyOpen
	}
	if level < VerifyOpen && !o.AllowWeakVerify {
		return "", fmt.Errorf("backup: verification at the %s level needs AllowWeakVerify", level)
	}
	_, sum, err := s.verifyWith(ctx, f.Path, f.ID, level, false)
	if errors.Is(err, ErrNoChecksum) && o.AllowWeakVerify {
		_, sum, err = s.verifyWith(ctx, f.Path, f.ID, level, true)
	}
	return sum, err
}

// compat is step 4 for a mediacore-backup/1 archive: the app, the levels, the
// Pebble format and the build's upgrade floors, all from the manifest. Owners
// the build lacks are restored dormant, with a warning. A floor that requires
// done data migrations cannot be proven from the manifest; the Inspector's open
// of the staged store applies it (a *storage.ErrUpgradeFloor either way).
func (s *Svc) compat(m *Manifest) (warnings []string, err error) {
	if m.App != s.o.AppID {
		return nil, fmt.Errorf("%w: the archive is of %q, this is %q", ErrWrongApp, m.App, s.o.AppID)
	}
	supported := storage.Supported(s.o.Owners)
	owners := make([]string, 0, len(m.Levels))
	for o := range m.Levels {
		owners = append(owners, o)
	}
	sort.Strings(owners)
	for _, o := range owners {
		have, ok := supported[storage.Owner(o)]
		switch {
		case !ok:
			warnings = append(warnings, fmt.Sprintf("module %s in the backup is not in this build: its data is restored and dormant", o))
		case m.Levels[o] > have:
			return nil, fmt.Errorf("%w: %s is at level %d, this build serves %d", ErrBackupTooNew, o, m.Levels[o], have)
		}
	}
	if s.o.PebbleFormat != 0 && m.PebbleFormat > s.o.PebbleFormat {
		return nil, fmt.Errorf("%w: Pebble format %d, this build's is %d", ErrBackupTooNew, m.PebbleFormat, s.o.PebbleFormat)
	}
	for _, own := range s.o.Owners {
		f := own.Spec.UpgradeFloor
		if f == nil {
			continue
		}
		have := m.Keyspaces[string(f.Owner)].Version
		if have < f.Version {
			return nil, &storage.ErrUpgradeFloor{Owner: f.Owner, Have: have, Floor: f.Version, InstallFirst: f.InstallFirst}
		}
	}
	for mod := range m.Modules {
		if _, ok := s.o.Modules[mod]; !ok {
			warnings = append(warnings, fmt.Sprintf("module %s in the backup is not in this build: its data is restored and dormant", mod))
		}
	}
	sort.Strings(warnings)
	return warnings, nil
}

// extractCore writes every entry of the archive into staging, each checked
// against the manifest as it streams, then the manifest itself beside them (step
// b's anchor), everything fsynced. It returns the manifest's SHA-256.
//
// verified is the archive file's SHA-256 step 2 vouched for. The archive was
// opened again at step 3, so the bytes extracted here must hash to it (the tee
// under a, whole once consume finished), or the file was replaced after it was
// verified and the call fails before the manifest is written; StageRestore then
// removes the staging directory. For a foreign archive this digest is the only
// tie between what is staged and what was verified: anyone can write a manifest
// that names the selected ID, and its MAC proves nothing here. verified is ""
// only when step 2 read no digest (a checksum-level, no-sidecar restore under
// AllowWeakVerify), which verified nothing to bind to; an own archive is then
// still held to the selected one by its MAC and step 3's ID check.
//
// The declared sizes (the manifest's entries and the manifest itself) are
// checked against the free space of staging's filesystem, margin included,
// before the first byte is written, and the extractor stops at that total: the
// archive's own size and the reader's limits say what it costs to decode, not
// what it costs to keep.
func (s *Svc) extractCore(ctx context.Context, a *openedArchive, staging, verified string) (string, error) {
	declared, err := declaredBytes(a.Manifest.Entries, "")
	if err != nil {
		return "", err
	}
	total, ok := addBytes(declared, uint64(len(a.ManifestBytes)))
	if !ok {
		return "", fmt.Errorf("%w: the declared sizes overflow", ErrInsufficientSpace)
	}
	if err := s.requireSpace(spaceClaim{dir: staging, bytes: total}); err != nil {
		return "", err
	}
	ex, err := backuparchive.NewExtractor(staging)
	if err != nil {
		return "", err
	}
	ex.SetBudget(budgetOf(total))
	cerr := a.consume(ctx, ex, "")
	if cerr == nil {
		cerr = bindVerified(a, verified)
	}
	if cerr == nil {
		_, cerr = ex.WriteFile(ManifestName, bytes.NewReader(a.ManifestBytes), nil)
	}
	if serr := errors.Join(ex.Sync(), ex.Close()); cerr == nil {
		cerr = serr
	}
	if cerr != nil {
		return "", cerr
	}
	return SumManifest(a.ManifestBytes), nil
}

// bindVerified refuses an archive whose bytes, as a read them, are not the ones
// step 2 vouched for (verified, "" for none: nothing to bind).
func bindVerified(a *openedArchive, verified string) error {
	if verified == "" {
		return nil
	}
	got, err := a.fileSHA256()
	if err != nil {
		return err
	}
	if !strings.EqualFold(got, verified) {
		return fmt.Errorf("%w: %w: the archive is not the one the verification accepted", ErrChecksumMismatch, backuparchive.ErrChanged)
	}
	return nil
}

// legacyStaged is what a staged legacy-abo/0 restore keeps beside the store: the
// archive's outer SHA-256 and the extracted files' names, sizes and SHA-256s,
// the anchor step b re-checks. A legacy archive has no per-entry digests of its
// own, so each file's digest is the one taken as it was written into staging,
// which lets core.backup.restore.rehash_on_boot re-hash a legacy restore too.
type legacyStaged struct {
	Format  string  `json:"format"`
	Archive string  `json:"archive_sha256"`
	Codec   string  `json:"codec"`
	Entries []Entry `json:"entries"`
}

const legacyManifestName = "legacy-manifest.json"

// extractLegacy is steps 6/7 for a legacy-abo/0 archive. verified is the
// archive's SHA-256 step 2 vouched for: the scan here must read the same bytes,
// or the archive was replaced after it was verified and backuparchive.ErrChanged
// refuses it before a byte is written (ExtractLegacy then holds the extraction
// to the scan's digest). A legacy archive has no MAC and no per-entry digest,
// so this digest is the only thing tying the staged store to the verified one.
// verified is "" only when step 2 read no digest (a checksum-level, no-sidecar
// restore under AllowWeakVerify), and then there is nothing to bind.
func (s *Svc) extractLegacy(ctx context.Context, archive, staging, verified string) (string, error) {
	info, err := backuparchive.ScanLegacy(ctx, archive, s.limits())
	if err != nil {
		return "", err
	}
	if verified != "" && !strings.EqualFold(info.SHA256, verified) {
		return "", fmt.Errorf("%w: %w: the archive is not the one the verification accepted", ErrChecksumMismatch, backuparchive.ErrChanged)
	}
	// The scan counted the bytes the extraction will write; they must fit before
	// any is written (ExtractLegacy stops at the same figure).
	if err := s.requireSpace(spaceClaim{dir: staging, bytes: uint64(info.Bytes)}); err != nil {
		return "", err
	}
	db := filepath.Join(staging, "db")
	if err := os.Mkdir(db, 0o700); err != nil {
		return "", err
	}
	written, err := backuparchive.ExtractLegacy(ctx, archive, info, db, s.limits())
	if err != nil {
		return "", err
	}
	ents := make([]Entry, 0, len(written))
	for _, w := range written {
		ents = append(ents, Entry{Path: dbPrefix + "/" + w.Name, Size: w.Size, SHA256: w.SHA256, Class: SystemOfRecord})
	}
	sort.Slice(ents, func(i, j int) bool { return ents[i].Path < ents[j].Path })
	return WriteLegacyStaged(staging, info.SHA256, info.Codec, ents)
}

// WriteLegacyStaged writes the legacy manifest of a staged legacy-abo/0 restore
// into stagingDir (the directory that holds the extracted store as db/, never
// the store itself: the store directory is moved onto the live path) and
// returns the manifest's SHA-256, the intent's manifest_sha256 that
// ReadStagedManifest and Recheck check it against. It is the one encoder of
// the format: core's own staging (extractLegacy) and a host that extracts a
// legacy archive itself (ABO's restore stager) both write it here, so what
// ReadStagedManifest decodes is what was written.
//
// archiveSHA256 is the SHA-256 of the archive's bytes, codec the compression
// the archive was read with (gzip, zstd or none), and entries the extracted
// files with the size and SHA-256 taken as each was written. Each entry's Path
// is slash-separated and relative to stagingDir (db/CURRENT), the way Recheck
// joins it. An entry whose path is not a relative path inside stagingDir, or
// that has no digest, is refused: the manifest would name a file Recheck
// cannot find, or one it cannot re-hash. The entries are written sorted by
// path, and the directory is synced so the manifest survives a crash with the
// intent that names it.
func WriteLegacyStaged(stagingDir, archiveSHA256, codec string, entries []Entry) (manifestSHA string, err error) {
	if stagingDir == "" || archiveSHA256 == "" {
		return "", errors.New("backup: write legacy manifest: the staging directory and the archive digest are required")
	}
	ents := make([]Entry, len(entries))
	copy(ents, entries)
	for _, e := range ents {
		if !fs.ValidPath(e.Path) || e.Path == "." {
			return "", fmt.Errorf("backup: write legacy manifest: %q is not a path inside the staging directory", e.Path)
		}
		if e.SHA256 == "" {
			return "", fmt.Errorf("backup: write legacy manifest: %q has no digest", e.Path)
		}
	}
	sort.Slice(ents, func(i, j int) bool { return ents[i].Path < ents[j].Path })
	b, err := json.Marshal(legacyStaged{Format: FormatLegacyABO, Archive: archiveSHA256, Codec: codec, Entries: ents})
	if err != nil {
		return "", err
	}
	if err := writeFileAtomic(filepath.Join(stagingDir, legacyManifestName), b); err != nil {
		return "", err
	}
	if err := syncDir(stagingDir); err != nil {
		return "", err
	}
	return SumManifest(b), nil
}

// UnreadableSecretsError is ErrUnreadableSecrets with how many distinct keys the
// archive's secret records need that the keyring lacks. It carries the count and
// never the key IDs: a key ID names a secret's key, so it stays out of the error
// text, the logs, the warnings and the API, which is why the one number is all
// a caller has to show. errors.Is(err, ErrUnreadableSecrets) holds for it.
type UnreadableSecretsError struct{ Count int }

func (e *UnreadableSecretsError) Error() string {
	return fmt.Sprintf("%s (%d distinct keys)", ErrUnreadableSecrets.Error(), e.Count)
}

// Is matches ErrUnreadableSecrets.
func (e *UnreadableSecretsError) Is(target error) bool { return target == ErrUnreadableSecrets }

// checkSecrets is step 5: every key ID the staged store's secret records
// reference must be in the keyring, unless the caller accepts the loss. The
// refusal and the warning count the missing keys; neither names one.
func (s *Svc) checkSecrets(info StoreInfo, o RestoreOptions) (warnings []string, err error) {
	have := map[string]bool{}
	for _, id := range s.o.Keyring.KeyIDs() {
		have[id] = true
	}
	missing := map[string]struct{}{}
	for _, id := range info.SecretKeyIDs {
		if !have[id] {
			missing[id] = struct{}{}
		}
	}
	if len(missing) == 0 {
		return nil, nil
	}
	if !o.AcceptUnreadableSecrets {
		return nil, &UnreadableSecretsError{Count: len(missing)}
	}
	return []string{fmt.Sprintf("secrets sealed under %d key(s) this install does not hold are unreadable and must be re-entered", len(missing))}, nil
}

// configCopy is one config file the archive holds, read from staging, that
// keepConfigCopies writes to restore/<id>/config.restored/.
type configCopy struct {
	name string
	data []byte
}

// configTargets places the archive's config file and boot record when the
// caller asked (ReplaceConfig), the archive holds the files themselves and the
// rename pre-check passes; otherwise it reads them for keepConfigCopies,
// which copies them to <state_dir>/restore/<id>/config.restored/ for the
// operator to merge once Stage created restore/<id>/. A file that cannot be
// read refuses the restore before anything is staged.
func (s *Svc) configTargets(staging, rid string, m *Manifest, o RestoreOptions) ([]restorejournal.Target, []configCopy, []string, error) {
	if m == nil || s.o.ConfigPath == "" {
		return nil, nil, nil, nil
	}
	cfgDir := filepath.Join(staging, "config")
	ents, err := os.ReadDir(cfgDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil, nil
	}
	if err != nil {
		return nil, nil, nil, err
	}
	live := map[string]string{filepath.Base(s.o.ConfigPath): s.o.ConfigPath}
	if s.o.BootRecordPath != "" {
		live[filepath.Base(s.o.BootRecordPath)] = s.o.BootRecordPath
	}
	var moves []restorejournal.Target
	for _, e := range ents {
		if to, ok := live[e.Name()]; ok && e.Type().IsRegular() {
			moves = append(moves, restorejournal.Target{From: filepath.Join(cfgDir, e.Name()), To: to})
		}
	}
	var warnings []string
	if m.ConfigRedacted {
		warnings = append(warnings, "the archive holds a redacted copy of the config file (it carried secrets); the live file is kept and the copy is staged for you to merge")
	}
	if o.ReplaceConfig && !m.ConfigRedacted {
		if err := restorejournal.Validate(s.probe(), moves); err == nil {
			return moves, nil, warnings, nil
		} else {
			// The refusal names the files and the filesystem; the log keeps it.
			s.o.log().Warn("backup: the config file or boot record cannot be swapped by rename; staging them for the operator", "restore", rid, "error", err)
			warnings = append(warnings, "the config file or boot record cannot be swapped by rename here; they are staged for you to merge")
		}
	}
	copies := []configCopy{}
	for _, mv := range moves {
		b, err := os.ReadFile(mv.From)
		if err != nil {
			return nil, nil, nil, err
		}
		copies = append(copies, configCopy{name: filepath.Base(mv.From), data: b})
	}
	return nil, copies, warnings, nil
}

// keepConfigCopies writes copies (configTargets', nil when the files are
// placed by the swap or the archive has none) to
// <state_dir>/restore/<id>/config.restored/, after Stage created
// restore/<id>/, and returns the warning that points the operator there. The
// restore is staged either way, so a write that fails is a warning: the files
// stay in the restore's staging directory beside the database, which the
// warning says.
func (s *Svc) keepConfigCopies(rid string, copies []configCopy) []string {
	if copies == nil {
		return nil
	}
	dst := filepath.Join(restorejournal.JournalDir(s.o.StateDir, rid), "config.restored")
	err := mkdirPrivate(dst)
	for _, c := range copies {
		if err != nil {
			break
		}
		err = writeFileAtomic(filepath.Join(dst, c.name), c.data)
	}
	if err != nil {
		s.o.log().Warn("backup: the archive's config files could not be copied for the operator", "restore", rid, "dir", dst, "error", err)
		return []string{"the archive's config files could not be copied to <state_dir>/restore/" + rid +
			"/config.restored; they are in the restore's staging directory beside the database"}
	}
	// The warning names the directory relative to the state directory, not the
	// host path; the log has the full one.
	s.o.log().Info("backup: the archive's config files are staged for the operator to merge", "restore", rid, "dir", dst)
	return []string{"the archive's config files are in <state_dir>/restore/" + rid + "/config.restored"}
}

// Pending reports the staged restore, nil when the slot holds none.
func (s *Svc) Pending(ctx context.Context) (*PendingRestore, error) {
	pending, taken, _, err := s.slot()
	if err != nil {
		return nil, err
	}
	if !taken {
		return nil, nil
	}
	if pending == nil {
		return &PendingRestore{Warnings: []string{"a restore is in flight or its intent does not decode"}}, nil
	}
	var w []string
	if n, ok := s.readStageNote(pending.ID); ok {
		w = n.Warnings
	}
	pr := pendingOf(*pending, w)
	return &pr, nil
}

// CancelRestore removes a staged restore that has not started: its intent and
// its staging directory. It refuses while a swap is in flight, which only a
// boot finishes.
func (s *Svc) CancelRestore(ctx context.Context) error {
	release, err := s.acquire()
	if err != nil {
		return err
	}
	defer release()
	pending, taken, inflight, err := s.slot()
	if err != nil {
		return err
	}
	if len(inflight) > 0 {
		return fmt.Errorf("%w: restore %s is in flight; boot this build once to finish it", restorejournal.ErrSwapPending, inflight[0])
	}
	if !taken {
		return nil
	}
	if err := os.Remove(restorejournal.PendingPath(s.o.StateDir)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := syncDir(restorejournal.Dir(s.o.StateDir)); err != nil {
		return err
	}
	if pending != nil && restorejournal.ValidID(pending.ID) {
		_ = os.RemoveAll(filepath.Dir(restorejournal.StagingDir(s.o.DBPath, pending.ID)))
	}
	return nil
}

// RevertLastRestore stages the undo point of the newest applied restore: its
// previous/ directory placed back as the live store, through the same swap,
// with kind revert (§5B.3.4 "Undo").
func (s *Svc) RevertLastRestore(ctx context.Context, o RestoreOptions) (PendingRestore, error) {
	if err := authorizeRestore(ctx, o); err != nil {
		return PendingRestore{}, err
	}
	release, err := s.acquire()
	if err != nil {
		return PendingRestore{}, err
	}
	defer release()
	if _, taken, _, err := s.slot(); err != nil {
		return PendingRestore{}, err
	} else if taken {
		return PendingRestore{}, restorejournal.ErrSwapPending
	}
	prevID, prevDB, err := s.undoPoint()
	if err != nil {
		return PendingRestore{}, err
	}
	now := s.o.now().UTC()
	rid := restorejournal.NewID(now)
	targets := []restorejournal.Target{{From: prevDB, To: s.o.DBPath}}
	var warnings []string
	if o.ReplaceConfig {
		for _, p := range []string{s.o.ConfigPath, s.o.BootRecordPath} {
			if p == "" {
				continue
			}
			from := restorejournal.SetAsideDest(s.o.StateDir, s.o.DBPath, prevID, p)
			if _, err := os.Lstat(from); err == nil {
				targets = append(targets, restorejournal.Target{From: from, To: p})
			}
		}
	}
	ttl := s.o.settings().IntentTTL
	if ttl <= 0 {
		ttl = intentTTLDefault
	}
	install := ""
	if s.o.Store != nil {
		install = s.o.Store.InstallID()
	}
	outgoing, err := s.outgoingSeq(ctx)
	if err != nil {
		return PendingRestore{}, err
	}
	in := restorejournal.Intent{
		ID: rid, Kind: restorejournal.KindRevert, DBPath: s.o.DBPath, Targets: targets,
		StagedByBuild: s.o.BuildID, ExpiresAt: now.Add(ttl), RequestedBy: s.actor(ctx), RequestedAt: now,
		InstallID: install, OutgoingSeq: outgoing,
	}
	if s.o.Stager == nil {
		return PendingRestore{}, errors.New("backup: restore needs a Stager")
	}
	fields := map[string]string{"kind": "revert", "undo": prevID}
	if s.o.Audit != nil {
		if err := s.o.Audit(ctx, "core.restore.stage", fields); err != nil {
			return PendingRestore{}, fmt.Errorf("backup: audit: %w", err)
		}
	}
	if err := s.o.Stager.Stage(ctx, in); err != nil {
		_ = os.RemoveAll(restorejournal.JournalDir(s.o.StateDir, rid))
		s.auditRefused(ctx, fields, err)
		s.o.Metrics.Restore(ctx, "rejected", o.Foreign)
		return PendingRestore{}, err
	}
	s.o.Metrics.Restore(ctx, "staged", o.Foreign)
	pr := pendingOf(in, warnings)
	if o.Restart && s.o.Restart != nil {
		if err := s.o.Restart(ctx); err != nil {
			pr.Warnings = append(pr.Warnings, s.restartWarning(err))
		}
	}
	return pr, nil
}

// undoPoint is the newest applied restore that still has its set-aside store.
func (s *Svc) undoPoint() (id, db string, err error) {
	ents, err := os.ReadDir(restorejournal.Dir(s.o.StateDir))
	if err != nil {
		return "", "", ErrNoUndoPoint
	}
	for _, e := range ents {
		if !e.IsDir() || !restorejournal.ValidID(e.Name()) {
			continue
		}
		switch lastJournalStep(filepath.Join(restorejournal.JournalDir(s.o.StateDir, e.Name()), restorejournal.JournalName)) {
		case "applied", "applied_offline":
		default:
			continue
		}
		cand := restorejournal.SetAsideDest(s.o.StateDir, s.o.DBPath, e.Name(), s.o.DBPath)
		if fi, err := os.Lstat(cand); err == nil && fi.IsDir() && e.Name() > id {
			id, db = e.Name(), cand
		}
	}
	if id == "" {
		return "", "", ErrNoUndoPoint
	}
	return id, db, nil
}

// lastJournalStep is the step of the swap journal's last record ("" when the
// journal is unreadable).
func lastJournalStep(p string) string {
	b, err := readBounded(p, 16<<20)
	if err != nil {
		return ""
	}
	lines := bytes.Split(bytes.TrimSpace(b), []byte("\n"))
	var r restorejournal.Record
	if len(lines) == 0 || json.Unmarshal(lines[len(lines)-1], &r) != nil {
		return ""
	}
	return r.Step
}

// ReadStagedManifest reads the manifest of the archive intent in staged into
// in.Staging and checks it against in.ManifestSHA256, the one read both step
// b's re-check (Recheck) and a restore boot's derivation of its source
// (kernel P4d) make. m is the core manifest, nil for a legacy archive (legacy
// true: HEAD's archive, which has no provenance, no journal sequence and no
// audit high-water mark); entries are the files the staging directory must
// hold either way. An intent that names no staging directory or manifest hash,
// a manifest that is missing, or one whose bytes do not hash to the intent's
// is an error: nothing about the source can be read from it.
func ReadStagedManifest(in restorejournal.Intent) (m *Manifest, entries []Entry, legacy bool, err error) {
	if in.Staging == "" || in.ManifestSHA256 == "" {
		return nil, nil, false, errors.New("the intent names no staging directory or manifest hash")
	}
	raw, err := readBounded(filepath.Join(in.Staging, ManifestName), MaxManifestBytes)
	if err == nil {
		if SumManifest(raw) != in.ManifestSHA256 {
			return nil, nil, false, errors.New("the staged manifest does not match the intent")
		}
		m, perr := ParseManifest(raw)
		if perr != nil {
			return nil, nil, false, perr
		}
		return m, m.Entries, false, nil
	}
	raw, lerr := readBounded(filepath.Join(in.Staging, legacyManifestName), MaxManifestBytes)
	if lerr != nil {
		return nil, nil, false, fmt.Errorf("no staged manifest: %w", err)
	}
	if SumManifest(raw) != in.ManifestSHA256 {
		return nil, nil, false, errors.New("the staged manifest does not match the intent")
	}
	var ls legacyStaged
	if json.Unmarshal(raw, &ls) != nil {
		return nil, nil, false, errors.New("the staged legacy manifest does not decode")
	}
	return nil, ls.Entries, true, nil
}

// Recheck is step b's re-check of a staged archive restore (decision D4), for
// restoreswap.Options.Recheck: the manifest in staging must hash to the
// intent's manifest_sha256, and every listed file must exist with its recorded
// size (and, when rehash reports true, its digest: core.backup.restore.rehash_on_boot;
// an entry with no digest then fails the check rather than being skipped).
// A revert has no archive: only its sources are checked. The kernel composes
// it with the swapper's default (the placements' rename pre-check) at F8-04.
func Recheck(rehash func() bool) func(ctx context.Context, in restorejournal.Intent) error {
	return func(ctx context.Context, in restorejournal.Intent) error {
		for _, t := range in.Targets {
			if _, err := os.Lstat(t.From); err != nil {
				return fmt.Errorf("the staged item %s is gone", t.From)
			}
		}
		if in.Kind != restorejournal.KindArchive {
			return nil
		}
		_, entries, _, err := ReadStagedManifest(in)
		if err != nil {
			return err
		}
		full := rehash != nil && rehash()
		for _, e := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			p := filepath.Join(in.Staging, filepath.FromSlash(e.Path))
			fi, err := os.Lstat(p)
			if err != nil || !fi.Mode().IsRegular() || fi.Size() != e.Size {
				return fmt.Errorf("the staged file %s is missing or its size changed", e.Path)
			}
			if full && e.SHA256 == "" {
				// A full re-hash with nothing to compare would be a size check that
				// reports itself as a re-hash.
				return fmt.Errorf("the staged file %s has no digest to re-hash against", e.Path)
			}
			if full {
				f, _, err := backuparchive.OpenRegular(p, 0)
				if err != nil {
					return err
				}
				if herr := errors.Join(hashEntry(ctxReader{ctx, f}, e), f.Close()); herr != nil {
					return herr
				}
			}
		}
		return nil
	}
}
