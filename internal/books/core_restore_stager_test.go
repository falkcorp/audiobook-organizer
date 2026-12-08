// file: internal/books/core_restore_stager_test.go
// version: 1.0.0
// guid: 7d2c9e41-5a38-4b06-8f1d-e04a63b95c78
// last-edited: 2026-11-22

package books

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"

	"github.com/falkcorp/audiobook-organizer/internal/backup"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/telemetry"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/legacybackup"
	"github.com/falkcorp/mediacore/app"
	corebackup "github.com/falkcorp/mediacore/backup"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/restorejournal"
)

// These are the restore stager's tests (restore_stager_test.go,
// swap_slot_test.go, the staging half of legacy_restore_test.go) run through
// coreRestoreStager over core's backup Service, F8-04a G2. The Service is the
// real one; what the kernel wires at F8-04b and books cannot import (it is
// core-internal) is stood in for: checkedSlotStager is restoreswap.Swapper's
// staging as far as books can observe it, the same public restorejournal calls
// restoreStager's backup.StageRestore makes (ValidateTargets, the rename
// pre-check, CreateIntent), and the Service's own audit and journal are left
// out (the keyring is empty, the markers are fixed).

// coreRestorer is the part of core's backup Service the stager uses (F8-04a
// G2): the catalogue, to name an archive file by its ID, and the staged
// restore.
type coreRestorer interface {
	List(ctx context.Context) ([]corebackup.Archive, error)
	StageRestore(ctx context.Context, id corebackup.ArchiveID, o corebackup.RestoreOptions) (corebackup.PendingRestore, error)
}

var _ coreRestorer = (*corebackup.Svc)(nil)

// coreRestoreStager is restoreStager over core's backup Service (F8-04a: the
// restore stager's re-point), with the same contract at the handler's seam
// (system.RestoreStager): stage the archive file filename of the backup
// directory in the one journaled swap slot, touching neither the live store
// nor its settings, and let the handler ask for the restart (RequestRestart).
//
// Since the flip (F8-04a) it is a test driver, not production code: the live
// restore is core's route, which stages through the kernel's swapper with
// books' step installed for every restore (app.Options.BackupBeforeStage,
// restoreBeforeStage). This drives the same Service with the same step through
// the per-request hook (corebackup.WithBeforeStage), which the Service runs in
// the same place (after the swapper's refusals, before its create), so the
// restore tests below keep exercising books' step over the real Service.
//
// What the Service now owns, that restoreStager passed per call: the state
// directory and store path, the binary ID and the live store's install ID (the
// intent's StagedByBuild and InstallID: backup.Options.BuildID and .Store), the
// legacy sidecar suffixes (the swapper derives them from the owners' specs),
// the open-with-this-build check (Options.Inspector) and the rename pre-check
// (the swapper's CheckStage). What this adds to it: the books-only HNSW
// ordering below.
//
// The caller's authority is not this type's to give. Core refuses every
// restore whose context carries no RestoreProof with Owner, and a foreign one
// (every legacy archive: it has no provenance) without Admin too
// (authorizeRestore). The handler establishes the proof after its own guards
// (interactive session, owner assurance) and puts it on the context it passes
// here, as the route of core/internal/backuphttp does; this type neither mints
// nor widens one.
type coreRestoreStager struct {
	svc     coreRestorer
	dir     string // the backup directory svc serves; a call for another is refused
	dbPath  string // the live store, whose HNSW clean-stop marker is discarded
	restart func(reason string)
}

// stagedRestore is what the driver staged: the intent's ID (restore/<ID>/ under
// the state directory), the archive's path, core's catalogue ID for it, and
// whether it was checked against its checksum sidecar. It is the shape HEAD's
// stager (internal/backup.StageRestore, deleted at the backup flip) answered.
type stagedRestore struct {
	ID, Archive, ArchiveID string
	Verified               bool
}

// StageRestore stages the archive filename in backupDir.
//
// Differences a caller can see, against restoreStager: the ArchiveID of the
// result is core's catalogue ID ("legacy-<stem>" for a legacy archive, the
// manifest's ID for a mediacore-backup/1 one), not the file's SHA-256; the
// error for an unknown file is still os.ErrNotExist, but the other refusals are
// core's sentinels (ErrChecksumMismatch, ErrBackupInProgress for a restore
// racing another one through the same Service, ...), which the handler maps in
// the fold; and the intent's RequestedBy is the Service's Actor(ctx), not
// requestedBy.
func (s coreRestoreStager) StageRestore(ctx context.Context, backupDir, filename string, verify bool, _ string, diverged func()) (stagedRestore, error) {
	// A Service lists one directory. Staging from another would stage an
	// archive no catalogue vouches for, so refuse rather than guess.
	if filepath.Clean(backupDir) != filepath.Clean(s.dir) {
		return stagedRestore{}, fmt.Errorf("books: restore: %q is not the backup directory the Service serves", backupDir)
	}
	list, err := s.svc.List(ctx)
	if err != nil {
		return stagedRestore{}, err
	}
	i := slices.IndexFunc(list, func(a corebackup.Archive) bool { return a.Name == filename })
	if i < 0 {
		return stagedRestore{}, fmt.Errorf("books: restore: no archive %q: %w", filename, os.ErrNotExist)
	}
	a := list[i]

	opts := corebackup.RestoreOptions{
		// A legacy archive predates provenance and an imported one is not this
		// install's: both are foreign restores, which is Admin on top of Owner.
		// An archive this install made needs neither.
		Foreign: a.Provenance != corebackup.Own,
		Verify:  corebackup.VerifyOpen,
	}
	if !verify {
		// restoreStager's verify=false still checked an archive that has a
		// checksum sidecar and staged one that has none unchecked: core's
		// checksum level with AllowWeakVerify is exactly that.
		opts.Verify, opts.AllowWeakVerify = corebackup.VerifyChecksum, true
	}

	// Once every check passed, before the intent: first the live HNSW store is
	// marked diverged, so this run's stop (the restart that applies the
	// restore) writes no clean-stop marker for the rows the swap replaces; then
	// the marker on disk goes (the offline commands' BeforeSwap), so the boot
	// after the swap reconciles the vector graph. In that order, so no stop
	// between the two can write the marker again. The Service runs the hook
	// after the swapper's own refusals and before its create (backup.BeforeStage),
	// or refuses the context (ErrBeforeStageUnsupported): a refused restore runs
	// neither step, and a staged one always ran both.
	var in restorejournal.Intent
	step := restoreBeforeStage(s.dbPath, diverged)
	ctx = corebackup.WithBeforeStage(ctx, func(ctx context.Context, intent restorejournal.Intent) error {
		in = intent
		return step(ctx, intent)
	})
	pr, err := s.svc.StageRestore(ctx, a.ID, opts)
	if err != nil {
		return stagedRestore{}, err
	}
	if in.ID == "" {
		// Unreachable while the Service wraps its Stager: it staged, so the
		// hook ran. Were it not, the restart would apply a restore whose
		// clean-stop marker was never discarded.
		return stagedRestore{}, errors.New("books: restore: staged without the before-stage step; the Service's Stager did not run it")
	}
	path := filepath.Join(s.dir, a.Name)
	return stagedRestore{
		ID: in.ID, Archive: path, ArchiveID: string(pr.ArchiveID),
		Verified: verify || hasChecksumSidecar(path),
	}, nil
}

// hasChecksumSidecar reports whether the archive at path has a checksum
// sidecar: what "verified" meant for a restore that did not ask to verify.
func hasChecksumSidecar(path string) bool {
	fi, err := os.Lstat(path + corebackup.ChecksumSidecar)
	return err == nil && fi.Mode().IsRegular()
}

// RequestRestart asks the kernel to restart the app (Lifecycle.RequestRestart:
// the stop order, then exit 75).
func (s coreRestoreStager) RequestRestart(reason string) { s.restart(reason) }

// legacySidecarSuffixes are books' LegacyGuard sidecar suffixes, the live
// store's sidecars the swap sets aside with it (the kernel's swapper derives
// the same list from its owners' specs; books is ABO's one owner with a
// guard, whose SidecarSuffix is database.StorageFormatSidecarSuffix).
func legacySidecarSuffixes() []string {
	return []string{database.StorageFormatSidecarSuffix}
}

// checkedSlotStager is a corebackup.CheckedStager over the one swap slot: its
// CheckStage is the refusals a stage makes before it writes, and its Stage is
// the write.
type checkedSlotStager struct {
	stateDir string
	probe    restorejournal.Probe // nil is the OS
	suffixes []string
	staged   *restorejournal.Intent // when set, the last intent Stage was handed
}

func (c checkedSlotStager) CheckStage(in restorejournal.Intent) error {
	probe := c.probe
	if probe == nil {
		probe = restorejournal.OSProbe()
	}
	if err := restorejournal.ValidateTargets(c.stateDir, in, c.suffixes); err != nil {
		return err
	}
	moves := append(restorejournal.SetAsides(c.stateDir, in, c.suffixes), in.Targets...)
	return restorejournal.Validate(probe, moves)
}

func (c checkedSlotStager) Stage(_ context.Context, in restorejournal.Intent) error {
	if c.staged != nil {
		*c.staged = in
	}
	return restorejournal.CreateIntent(c.stateDir, in)
}

// plainSlotStager is a Stager that cannot check: the Service refuses a hook.
type plainSlotStager struct{ stateDir string }

func (p plainSlotStager) Stage(_ context.Context, in restorejournal.Intent) error {
	return restorejournal.CreateIntent(p.stateDir, in)
}

// ownerProof is what the handler establishes after its guards, for a caller
// who is the owner and an admin.
func ownerProof(ctx context.Context) context.Context {
	return corebackup.WithRestoreProof(ctx, corebackup.RestoreProof{Owner: true, Admin: true})
}

// flipOwners are the storage owners the real restore opens an archive's store
// with (restoreStager's VerifyStore: StandaloneOptions): books' spec with the
// flip's level step, and core's level owner. A store HEAD's own offline open
// raised to the flip's level is "from a newer build" to books' bare R1 spec.
func flipOwners() []storage.OwnerSpec {
	o := StandaloneOptions(database.StandaloneOptions{})
	return append([]storage.OwnerSpec{{Owner: database.BooksOwner, Enabled: true, Spec: o.Spec(database.BooksSpec(nil))}}, o.ExtraOwners...)
}

// coreStager is the books stager over a Service on h's stopped store, with a
// restart that only counts.
func (h *offlineABO) coreStager(restarts *int, stager corebackup.Stager) coreRestoreStager {
	h.t.Helper()
	return newCoreRestoreStager(h.t, coreStagerSite{dir: backup.ResolveDir("", h.path), stateDir: h.state, dbPath: h.path},
		stager, func(string) { *restarts++ })
}

// coreStagerSite is where a test's core restore runs: the backup directory the
// Service lists, the swap slot's state directory and the live store, with the
// binary ID the intent is staged under and the Service's clock (both zero: the
// running binary's and the wall clock).
type coreStagerSite struct {
	dir, stateDir, dbPath string
	buildID               string
	clock                 func() time.Time
}

// newCoreRestoreStager is the books stager over a core backup Service built for
// site, as the kernel builds it (the flip's owners, the legacy keyring and
// markers, books' archive prefix), staging into stager (nil: the swap slot).
func newCoreRestoreStager(t testing.TB, site coreStagerSite, stager corebackup.Stager, restart func(string)) coreRestoreStager {
	t.Helper()
	build, err := app.BinaryID(app.Options{Version: telemetry.Version()})
	require.NoError(t, err)
	staged := build
	if site.buildID != "" {
		staged = site.buildID
	}
	owners := flipOwners()
	if stager == nil {
		stager = checkedSlotStager{stateDir: site.stateDir, suffixes: legacySidecarSuffixes()}
	}
	svc, err := corebackup.New(corebackup.Options{
		AppID: AppID, AppVersion: telemetry.Version(), CoreVersion: "test", BuildID: staged,
		Prefix: archivePrefix, Dir: site.dir, StateDir: site.stateDir, DBPath: site.dbPath,
		Owners: owners, Keyring: legacyKeys{}, Markers: legacyMarkers{}, Stager: stager,
		Settings:  legacySettings,
		Inspector: &corebackup.StorageInspector{Base: storage.OpenOptions{Owners: owners, Build: build}},
		Clock:     site.clock,
	})
	require.NoError(t, err)
	return coreRestoreStager{svc: svc, dir: site.dir, dbPath: site.dbPath, restart: restart}
}

// makeArchive is HEAD's own archive of h's store (a legacy-abo/0 file with its
// checksum sidecar).
func (h *offlineABO) makeArchive() *legacybackup.BackupInfo {
	h.t.Helper()
	info, err := legacybackup.CreateBackup(h.path, "pebble", legacybackup.BackupConfig{BackupDir: backup.ResolveDir("", h.path), MaxBackups: 5})
	require.NoError(h.t, err)
	return info
}

// TestCoreRestoreStager_StagesALegacyArchive: the happy path through the
// Service, and what the handler reads off the result: the intent's ID (the
// slot's), the archive's path, the catalogue ID (legacy-<stem>, not a
// digest) and that it was verified.
func TestCoreRestoreStager_StagesALegacyArchive(t *testing.T) {
	h := newOfflineABO(t)
	info := h.makeArchive()
	build, err := app.BinaryID(app.Options{Version: telemetry.Version()})
	require.NoError(t, err)

	restarts := 0
	var in restorejournal.Intent
	st := h.coreStager(&restarts, checkedSlotStager{stateDir: h.state, suffixes: legacySidecarSuffixes(), staged: &in})
	got, err := st.StageRestore(ownerProof(context.Background()), filepath.Dir(info.Path), info.Filename, true, "user:alfred", nil)
	require.NoError(t, err)

	pending := h.slot().Pending
	require.NotNil(t, pending, "nothing staged")
	assert.Equal(t, pending.ID, got.ID)
	assert.Equal(t, got.ID, in.ID, "the result names the intent the Stager was handed")
	assert.Equal(t, info.Path, got.Archive)
	assert.Equal(t, corebackup.LegacyIDPrefix+strings.TrimSuffix(info.Filename, ".tar.gz"), got.ArchiveID)
	assert.True(t, got.Verified)
	assert.Equal(t, restorejournal.KindArchive, pending.Kind)
	assert.Equal(t, build, in.StagedByBuild)
	assert.Equal(t, h.path, in.DBPath)
	assert.Equal(t, []string{got.ID}, h.stagingLeft())
	assert.Zero(t, restarts, "staging asked for the restart; that is the handler's call after its 202")
	st.RequestRestart("restore " + got.ID + " staged")
	assert.Equal(t, 1, restarts)
}

// TestCoreRestoreStager_RefusesAStoreThisBuildCannotOpen is
// TestRestoreStagerRefusesAStoreThisBuildCannotOpen through the Service: the
// Inspector opens the extracted store with this build's guard before it
// stages, so a store the boot after the swap would refuse is refused now, the
// slot left empty, nothing left extracted and neither HNSW step run.
func TestCoreRestoreStager_RefusesAStoreThisBuildCannotOpen(t *testing.T) {
	h := newOfflineABO(t)
	src := filepath.Join(tempDir(t), "joker.pebble")
	headStoreAt(t, src, nil)
	db, err := pebble.Open(src, &pebble.Options{FormatMajorVersion: database.PebbleFormatMajorVersion})
	require.NoError(t, err)
	require.NoError(t, db.Set([]byte("c/rogue"), []byte("x"), pebble.Sync))
	require.NoError(t, db.Close())
	backups := backup.ResolveDir("", h.path)
	info, err := legacybackup.CreateBackup(src, "pebble", legacybackup.BackupConfig{BackupDir: backups, MaxBackups: 5})
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(h.marker), 0o700))
	require.NoError(t, os.WriteFile(h.marker, []byte(`{"version":1,"model":""}`+"\n"), 0o644))

	restarts, marked := 0, 0
	_, err = h.coreStager(&restarts, nil).StageRestore(ownerProof(context.Background()), backups, info.Filename, true, "user:alfred", func() { marked++ })
	require.ErrorIs(t, err, storage.ErrForeignKeys)
	require.False(t, h.slot().Busy(), "a refused restore was staged: %+v", h.slot())
	assert.Empty(t, h.stagingLeft(), "the refused restore left its extraction")
	assert.Zero(t, restarts)
	assert.Zero(t, marked, "a refused restore marked the HNSW store diverged")
	assert.True(t, exists(h.marker), "a refused restore discarded the clean-stop marker")
}

// TestCoreRestoreStager_MovesTheBooksSidecar is TestRestoreStagerMovesTheBooksSidecar
// through the Service: the swap sets books' storage-format sidecar aside with
// the store, so the stager's check pre-checks that rename too, and one the swap
// could not move refuses the restore at staging, before anything is extracted
// and before either HNSW step.
func TestCoreRestoreStager_MovesTheBooksSidecar(t *testing.T) {
	h := newOfflineABO(t)
	sidecar := database.StorageFormatSidecarPath(h.path)
	require.FileExists(t, sidecar, "the booted store has no storage-format sidecar to move")
	info := h.makeArchive()
	require.NoError(t, os.MkdirAll(filepath.Dir(h.marker), 0o700))
	require.NoError(t, os.WriteFile(h.marker, []byte(`{"version":1,"model":""}`+"\n"), 0o644))

	restarts, marked := 0, 0
	st := h.coreStager(&restarts, checkedSlotStager{
		stateDir: h.state, suffixes: legacySidecarSuffixes(),
		probe: itemElsewhere{restorejournal.OSProbe(), sidecar},
	})
	_, err := st.StageRestore(ownerProof(context.Background()), filepath.Dir(info.Path), info.Filename, true, "user:alfred", func() { marked++ })
	require.ErrorIs(t, err, restorejournal.ErrRenameRefused)
	require.False(t, h.slot().Busy(), "a refused restore was staged: %+v", h.slot())
	assert.Empty(t, h.stagingLeft(), "the refused restore left its extraction")
	assert.Zero(t, marked, "a restore the swap would refuse marked the HNSW store diverged")
	assert.True(t, exists(h.marker), "a restore the swap would refuse discarded the clean-stop marker")
}

// TestCoreRestoreStager_MarksDivergedBeforeTheMarkerAndTheIntent is
// TestRestoreStagerMarksDivergedBeforeTheMarkerAndTheIntent through the
// Service: the divergence mark runs once, while the clean-stop marker is still
// on disk and before the intent is written, then the marker is discarded. A
// restore of a file that is not there marks nothing.
func TestCoreRestoreStager_MarksDivergedBeforeTheMarkerAndTheIntent(t *testing.T) {
	h := newOfflineABO(t)
	info := h.makeArchive()
	require.NoError(t, os.MkdirAll(filepath.Dir(h.marker), 0o700))
	require.NoError(t, os.WriteFile(h.marker, []byte(`{"version":1,"model":""}`+"\n"), 0o644))

	restarts := 0
	type seen struct{ marker, staged bool }
	var marks []seen
	diverged := func() { marks = append(marks, seen{marker: exists(h.marker), staged: h.slot().Busy()}) }
	ctx := ownerProof(context.Background())
	st := h.coreStager(&restarts, nil)

	_, err := st.StageRestore(ctx, filepath.Dir(info.Path), "riddler.tar.gz", true, "user:alfred", diverged)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.Empty(t, marks, "a refused restore marked the HNSW store diverged")
	require.True(t, exists(h.marker), "a refused restore discarded the marker")

	_, err = st.StageRestore(ctx, filepath.Dir(info.Path), info.Filename, true, "user:alfred", diverged)
	require.NoError(t, err)
	require.Equal(t, []seen{{marker: true, staged: false}}, marks, "the mark: once, with the marker still on disk and nothing staged")
	require.False(t, exists(h.marker), "the marker survived the stage")
	require.True(t, h.slot().Busy(), "nothing staged")
}

// TestCoreRestoreStager_NeedsTheOwnerProof: core refuses a restore whose
// context carries no owner proof, and a foreign one (every legacy archive)
// without admin; the stager neither mints a proof nor reaches either HNSW step
// for the refusal. This is what keeps the handler's guards the only way in.
func TestCoreRestoreStager_NeedsTheOwnerProof(t *testing.T) {
	h := newOfflineABO(t)
	info := h.makeArchive()
	require.NoError(t, os.MkdirAll(filepath.Dir(h.marker), 0o700))
	require.NoError(t, os.WriteFile(h.marker, []byte(`{"version":1,"model":""}`+"\n"), 0o644))

	restarts, marked := 0, 0
	st := h.coreStager(&restarts, nil)
	for name, ctx := range map[string]context.Context{
		"no proof":         context.Background(),
		"owner, not admin": corebackup.WithRestoreProof(context.Background(), corebackup.RestoreProof{Owner: true}),
		"admin, not owner": corebackup.WithRestoreProof(context.Background(), corebackup.RestoreProof{Admin: true}),
		"the zero proof":   corebackup.WithRestoreProof(context.Background(), corebackup.RestoreProof{}),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := st.StageRestore(ctx, filepath.Dir(info.Path), info.Filename, true, "user:alfred", func() { marked++ })
			require.ErrorIs(t, err, corebackup.ErrRestoreNotAuthorized)
			require.False(t, h.slot().Busy(), "an unauthorized restore was staged")
			assert.Empty(t, h.stagingLeft())
			assert.Zero(t, marked, "an unauthorized restore marked the HNSW store diverged")
			assert.True(t, exists(h.marker), "an unauthorized restore discarded the clean-stop marker")
		})
	}
}

// TestCoreRestoreStager_NeedsAServiceThatRunsTheHook: a Service whose Stager
// cannot check an intent before it writes cannot run the stager's before-stage
// step between the checks and the create, so it refuses before anything is
// read, rather than stage a restore whose clean-stop marker was never
// discarded.
func TestCoreRestoreStager_NeedsAServiceThatRunsTheHook(t *testing.T) {
	h := newOfflineABO(t)
	info := h.makeArchive()
	require.NoError(t, os.MkdirAll(filepath.Dir(h.marker), 0o700))
	require.NoError(t, os.WriteFile(h.marker, []byte(`{"version":1,"model":""}`+"\n"), 0o644))

	restarts, marked := 0, 0
	st := h.coreStager(&restarts, plainSlotStager{stateDir: h.state})
	_, err := st.StageRestore(ownerProof(context.Background()), filepath.Dir(info.Path), info.Filename, true, "user:alfred", func() { marked++ })
	require.ErrorIs(t, err, corebackup.ErrBeforeStageUnsupported)
	require.False(t, h.slot().Busy(), "a restore was staged without its before-stage step")
	assert.Empty(t, h.stagingLeft())
	assert.Zero(t, marked)
	assert.True(t, exists(h.marker))
}

// stagedWithoutHook is a Service that reports a staged restore without ever
// running the before-stage hook, which core's Service never does while it wraps
// a CheckedStager: it stands in for one that did, to show the stager does not
// report that restore as staged.
type stagedWithoutHook struct{ archive corebackup.Archive }

func (f stagedWithoutHook) List(context.Context) ([]corebackup.Archive, error) {
	return []corebackup.Archive{f.archive}, nil
}

func (f stagedWithoutHook) StageRestore(context.Context, corebackup.ArchiveID, corebackup.RestoreOptions) (corebackup.PendingRestore, error) {
	return corebackup.PendingRestore{}, nil
}

// TestCoreRestoreStager_NeverReportsARestoreStagedWithoutTheHook: if the Service
// stages without having run the hook, the restart that would apply the restore
// would boot on a clean-stop marker nobody discarded, so the stager refuses to
// hand it to the handler.
func TestCoreRestoreStager_NeverReportsARestoreStagedWithoutTheHook(t *testing.T) {
	dir := tempDir(t)
	st := coreRestoreStager{
		svc:    stagedWithoutHook{corebackup.Archive{ID: "legacy-gotham", Name: "gotham.tar.gz", Provenance: corebackup.Own}},
		dir:    dir,
		dbPath: filepath.Join(dir, "batcave.pebble"),
	}
	diverged := 0
	got, err := st.StageRestore(ownerProof(context.Background()), dir, "gotham.tar.gz", true, "user:alfred", func() { diverged++ })
	require.Error(t, err)
	assert.Contains(t, err.Error(), "before-stage")
	assert.Equal(t, stagedRestore{}, got)
	assert.Zero(t, diverged)
}

// TestCoreRestoreStager_ReadsOnlyItsOwnDirectoryAndCatalogue: the stager
// stages a file the Service's catalogue lists, from the directory the Service
// serves; another directory, a path that climbs, and a file the catalogue does
// not know are all refused with nothing staged.
func TestCoreRestoreStager_ReadsOnlyItsOwnDirectoryAndCatalogue(t *testing.T) {
	h := newOfflineABO(t)
	info := h.makeArchive()
	restarts := 0
	st := h.coreStager(&restarts, nil)
	ctx := ownerProof(context.Background())

	_, err := st.StageRestore(ctx, tempDir(t), info.Filename, true, "user:alfred", nil)
	require.Error(t, err, "a restore from a directory the Service does not serve")

	for _, name := range []string{"../" + info.Filename, filepath.Join(filepath.Dir(info.Path), info.Filename), "", "riddler.tar.gz"} {
		_, err := st.StageRestore(ctx, filepath.Dir(info.Path), name, true, "user:alfred", nil)
		require.ErrorIs(t, err, os.ErrNotExist, "file %q", name)
	}
	require.False(t, h.slot().Busy(), "a refused restore was staged: %+v", h.slot())
	assert.Empty(t, h.stagingLeft())
}

// TestCoreRestoreStager_VerifyFalse is the legacy stager's verify flag through
// the Service: asked to verify, an archive with no checksum sidecar is refused;
// not asked, one with a sidecar is still checked against it (and reports
// verified) and one without is staged unverified.
func TestCoreRestoreStager_VerifyFalse(t *testing.T) {
	ctx := ownerProof(context.Background())
	t.Run("sidecar present", func(t *testing.T) {
		h := newOfflineABO(t)
		info := h.makeArchive()
		restarts := 0
		got, err := h.coreStager(&restarts, nil).StageRestore(ctx, filepath.Dir(info.Path), info.Filename, false, "user:alfred", nil)
		require.NoError(t, err)
		assert.True(t, got.Verified, "an archive with a sidecar reports it was checked against it")
	})
	t.Run("a corrupted archive with a sidecar is refused without verify too", func(t *testing.T) {
		h := newOfflineABO(t)
		info := h.makeArchive()
		f, err := os.OpenFile(info.Path, os.O_WRONLY|os.O_APPEND, 0)
		require.NoError(t, err)
		_, err = f.WriteString("joker")
		require.NoError(t, err)
		require.NoError(t, f.Close())
		restarts := 0
		_, err = h.coreStager(&restarts, nil).StageRestore(ctx, filepath.Dir(info.Path), info.Filename, false, "user:alfred", nil)
		require.ErrorIs(t, err, corebackup.ErrChecksumMismatch)
		require.False(t, h.slot().Busy())
	})
	t.Run("sidecar absent", func(t *testing.T) {
		h := newOfflineABO(t)
		info := h.makeArchive()
		require.NoError(t, os.Remove(info.Path+corebackup.ChecksumSidecar))
		restarts := 0
		st := h.coreStager(&restarts, nil)
		_, err := st.StageRestore(ctx, filepath.Dir(info.Path), info.Filename, true, "user:alfred", nil)
		require.Error(t, err, "verify=true staged an archive with no checksum sidecar")
		require.False(t, h.slot().Busy(), "a refused restore was staged")
		got, err := st.StageRestore(ctx, filepath.Dir(info.Path), info.Filename, false, "user:alfred", nil)
		require.NoError(t, err)
		assert.False(t, got.Verified, "an archive staged with no sidecar reported it was verified")
	})
}

// TestCoreRestoreStager_SwapSlotExclusive is TestSwapSlotExclusive through the
// Service: the one swap slot holds one intent, whoever staged it. A restore
// staged here refuses `storage reset` with ErrSwapPending and the in-place
// offline restore supersedes it; a reset staged first refuses the restore
// before it extracts anything; and of several restores racing for the slot
// exactly one is staged, whether they share a Service (the Service's own
// exclusion refuses the others, ErrBackupInProgress, or the slot does) or each
// has its own (the slot's one create decides, ErrSwapPending).
func TestCoreRestoreStager_SwapSlotExclusive(t *testing.T) {
	ctx := ownerProof(context.Background())

	t.Run("restore first", func(t *testing.T) {
		h := newOfflineABO(t)
		info := h.makeArchive()
		restarts := 0
		staged, err := h.coreStager(&restarts, nil).StageRestore(ctx, filepath.Dir(info.Path), info.Filename, true, "user:alfred", nil)
		require.NoError(t, err)
		require.Equal(t, staged.ID, h.slot().Pending.ID)

		out, err := h.run("storage reset", "--kind", "store", "--confirm", "RESET")
		require.ErrorIs(t, err, restorejournal.ErrSwapPending, out)
		require.Equal(t, staged.ID, h.slot().Pending.ID, "a refused stager changed the slot")
		assert.Equal(t, restorejournal.KindArchive, h.slot().Pending.Kind)
		assert.Equal(t, []string{staged.ID}, h.stagingLeft())

		out, err = h.run("storage restore-offline", "--archive", info.Path, "--accept-loss")
		require.NoError(t, err, out)
		assert.Contains(t, out, staged.ID)
		var steps []string
		for _, r := range journalOf(t, h.state, staged.ID) {
			steps = append(steps, r.Step)
		}
		assert.Equal(t, "rejected", steps[len(steps)-1], "the superseded restore's journal: %v", steps)
		require.False(t, h.slot().Busy())
	})

	t.Run("reset first", func(t *testing.T) {
		h := newOfflineABO(t)
		info := h.makeArchive()
		out, err := h.run("storage reset", "--kind", "store", "--confirm", "RESET")
		require.NoError(t, err, out)
		reset := h.slot().Pending
		require.NotNil(t, reset)
		require.Equal(t, restorejournal.KindReset, reset.Kind)

		restarts, marked := 0, 0
		_, err = h.coreStager(&restarts, nil).StageRestore(ctx, filepath.Dir(info.Path), info.Filename, true, "user:alfred", func() { marked++ })
		require.ErrorIs(t, err, restorejournal.ErrSwapPending)
		require.Equal(t, reset.ID, h.slot().Pending.ID, "a refused stager changed the slot")
		assert.Empty(t, h.stagingLeft(), "the refused restore extracted the archive")
		assert.Zero(t, restarts)
		assert.Zero(t, marked, "a restore refused for a taken slot marked the HNSW store diverged")
	})

	race := func(t *testing.T, stagerFor func(h *offlineABO, restarts *int) coreRestoreStager, refused func(error) bool) {
		h := newOfflineABO(t)
		info := h.makeArchive()
		const n = 6
		restarts := 0
		var (
			wg   sync.WaitGroup
			mu   sync.Mutex
			won  []string
			lost int
			errs []error
		)
		stagers := make([]coreRestoreStager, n)
		for i := range stagers {
			stagers[i] = stagerFor(h, &restarts)
		}
		for i := range n {
			wg.Go(func() {
				got, err := stagers[i].StageRestore(ctx, filepath.Dir(info.Path), info.Filename, true, "user:alfred", nil)
				mu.Lock()
				defer mu.Unlock()
				switch {
				case err == nil:
					won = append(won, got.ID)
				case refused(err):
					lost++
				default:
					errs = append(errs, err)
				}
			})
		}
		wg.Wait()
		require.Empty(t, errs)
		require.Len(t, won, 1, "stagers that won the slot")
		require.Equal(t, n-1, lost)
		require.Equal(t, won[0], h.slot().Pending.ID)
		assert.Equal(t, won, h.stagingLeft(), "a losing stager left its extraction")
	}
	t.Run("racing restores, one Service each", func(t *testing.T) {
		race(t, func(h *offlineABO, restarts *int) coreRestoreStager { return h.coreStager(restarts, nil) },
			func(err error) bool { return errors.Is(err, restorejournal.ErrSwapPending) })
	})
	t.Run("racing restores, one shared Service", func(t *testing.T) {
		var shared coreRestoreStager
		var once sync.Once
		race(t, func(h *offlineABO, restarts *int) coreRestoreStager {
			once.Do(func() { shared = h.coreStager(restarts, nil) })
			return shared
		}, func(err error) bool {
			return errors.Is(err, restorejournal.ErrSwapPending) || errors.Is(err, corebackup.ErrBackupInProgress)
		})
	})
}

// stageWithBooksCoreStager is stageWithCore through books' stager: it stages
// archive (a legacy-abo/0 file) in work's state directory as the handler would,
// after the handler's guards (an owner proof), and returns the intent's ID.
// The HNSW clean-stop marker of the store being replaced is discarded by the
// stager, not by the test.
func stageWithBooksCoreStager(t *testing.T, work, archive string) string {
	t.Helper()
	m := archiveName.FindStringSubmatch(filepath.Base(archive))
	require.NotNil(t, m, "archive name %q", filepath.Base(archive))
	stateDir := filepath.Join(work, "state")
	build, err := app.BinaryID(app.Options{Version: telemetry.Version()})
	require.NoError(t, err)
	owners := flipOwners()
	var in restorejournal.Intent
	dir := filepath.Dir(archive)
	svc, err := corebackup.New(corebackup.Options{
		AppID: AppID, AppVersion: telemetry.Version(), CoreVersion: "test", BuildID: build,
		Prefix: m[1], Dir: dir, StateDir: stateDir, DBPath: storeDB(work),
		Owners: owners, Keyring: legacyKeys{}, Markers: legacyMarkers{},
		Stager:    checkedSlotStager{stateDir: stateDir, suffixes: legacySidecarSuffixes(), staged: &in},
		Settings:  legacySettings,
		Inspector: &corebackup.StorageInspector{Base: storage.OpenOptions{Owners: owners, Build: build}},
	})
	require.NoError(t, err)
	st := coreRestoreStager{svc: svc, dir: dir, dbPath: storeDB(work), restart: func(string) {}}

	marked := 0
	got, err := st.StageRestore(ownerProof(t.Context()), dir, filepath.Base(archive), true, "user:alfred", func() { marked++ })
	require.NoError(t, err)
	require.Equal(t, 1, marked, "the divergence mark")
	require.True(t, strings.HasPrefix(got.ArchiveID, corebackup.LegacyIDPrefix), "archive id %q", got.ArchiveID)
	require.True(t, got.Verified)

	slot, err := restorejournal.ReadSlot(vfs.Default, stateDir)
	require.NoError(t, err)
	require.True(t, slot.Busy(), "nothing staged in the one slot")
	require.NotNil(t, slot.Pending)
	require.Equal(t, got.ID, slot.Pending.ID, "the result names the intent in the slot")
	require.Equal(t, build, in.StagedByBuild)
	require.Equal(t, uint64(legacyJournalHead), in.OutgoingSeq, "the staged intent carries the live journal head")
	return slot.Pending.ID
}

// itemElsewhere reports one item on another device than everything else, as
// a sidecar on another filesystem than its set-aside directory.
type itemElsewhere struct {
	restorejournal.Probe
	item string
}

func (p itemElsewhere) ItemDev(path string) (uint64, error) {
	d, err := p.Probe.ItemDev(path)
	if filepath.Clean(path) == p.item {
		d++
	}
	return d, err
}
