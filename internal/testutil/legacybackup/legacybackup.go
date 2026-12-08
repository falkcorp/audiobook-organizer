// file: internal/testutil/legacybackup/legacybackup.go
// version: 1.0.0
// guid: 930d7f23-54f5-4e24-b367-01fbe7163a75
// last-edited: 2026-12-08

// Package legacybackup is HEAD's backup writer (format legacy-abo/0), kept as
// test fixture code only. Production stopped writing this format at the F8
// backup flip (F8-04a): the pre-organize backup is core's
// Deps.Backup.Ensure, which writes mediacore-backup/1. Archives already on
// disk in this format are still read (core's catalogue lists them as
// legacy-*; internal/backup.ExtractStore and core's ExtractStore extract
// them), so tests still need to make one, and this package is how. Only
// _test.go files import it; scripts/deadcode-ratchet.py skips testutil
// packages, so a production caller would go unnoticed by that gate.
//
// The code is moved from internal/backup/backup.go as it stood at the flip,
// with its retention, space guard and checkpoint staging, because tests pin
// those behaviours of the archives HEAD left on production disks.
package legacybackup

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/backup"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/mediacore/library"
)

// sidecarPath returns the path of the sidecar file CreateBackup writes next
// to backupPath, holding a sha256sum(1)-formatted line. It names the same
// file internal/backup.ExtractStore checks.
func sidecarPath(backupPath string) string {
	return backupPath + ".sha256"
}

// Checkpointable is satisfied by PebbleStore. The backup handler type-asserts
// to this interface at runtime; callers without PebbleStore fall back to the
// live-file copy path. Not part of the main database.Store interface to avoid
// propagating to every mock.
type Checkpointable interface {
	// Checkpoint writes a consistent snapshot of the database to destDir.
	// destDir must not exist.
	Checkpoint(destDir string) error
}

// BackupInfo contains information about a backup
type BackupInfo struct {
	Filename     string    `json:"filename"`
	Path         string    `json:"path"`
	Size         int64     `json:"size"`
	Checksum     string    `json:"checksum"`
	DatabaseType string    `json:"database_type"`
	CreatedAt    time.Time `json:"created_at"`
}

// Progress phases reported through BackupConfig.Progress. A phase is entered
// once and then re-reported as it advances; a caller that only cares about
// "something moved" can ignore the name entirely.
const (
	// PhaseCheckpoint: flushing and hard-linking the Pebble snapshot. Reported
	// once on entry and once on completion — Checkpoint() is opaque to us, so
	// there is nothing honest to report in between.
	PhaseCheckpoint = "checkpoint"
	// PhaseArchive: walking the snapshot and writing tar+gzip. Reported per
	// file, so filesDone/bytesDone strictly increase while real work happens.
	PhaseArchive = "archive"
	// PhaseChecksum: SHA-256 over the finished archive. Reported per chunk.
	PhaseChecksum = "checksum"
)

// BackupProgress receives evidence that a backup is making forward progress.
//
// WHY THE COUNTERS AND NOT JUST A TICK: the caller for this is the pre-organize
// auto-backup, whose whole problem is that the ops-registry watchdog CANCELS an
// operation that goes ProgressTimeout (default 5m) without an UpdateProgress
// stamp — see internal/operations/registry/watchdog.go. A ticker that stamps on
// a timer would satisfy the watchdog whether or not the backup was alive, which
// turns a hang detector into a hang concealer. filesDone and bytesDone come off
// the actual archive walk, so a stalled backup stops producing them and the
// watchdog still fires.
//
// Optional; nil disables reporting. Called synchronously on the backup's
// goroutine, so implementations must not block — throttle inside the callback.
//
// A non-nil error from the callback aborts the backup at that point -- between
// files in the archive walk, between chunks in the checksum pass -- and the
// partial archive is removed. The organizer uses this as its scan stand-down
// checkpoint: a scan quiesced during auto-backup parks between files instead of
// finishing a multi-minute archive first.
type BackupProgress func(phase string, filesDone int, bytesDone int64) error

// BackupConfig holds backup configuration
type BackupConfig struct {
	BackupDir  string
	MaxBackups int
	// MaxTotalBytes bounds the COMBINED size of retained archives. Zero means
	// unlimited.
	//
	// MaxBackups alone is not a usable bound. It was set to 10 when an archive
	// was 247 MB (2.5 GB retained). Production archives are now ~15 GB, so the
	// same policy targets 150 GB -- on a 141 GB filesystem. On 2026-08-29 that
	// filled the disk, PebbleDB took a fatal commit error writing its WAL to
	// the same filesystem, and the process died and was restarted by systemd
	// every ~17 minutes for hours. A count bound cannot express "do not consume
	// the disk" when the thing being counted grows 60x.
	MaxTotalBytes uint64

	// Compression selects the archive format: "gzip", "zstd" or "none".
	//
	// Empty means gzip. That is load-bearing, not laziness: config is persisted
	// as a full-struct marshal with no `omitempty`, so this field arrives as ""
	// in every config blob written before it existed, and every archive written
	// before it existed is gzip. Both have to keep meaning gzip.
	Compression string

	// CompressionLevel is interpreted by the selected codec. Zero means "codec
	// default" -- it does NOT mean gzip.NoCompression. See LevelDefault for why
	// that distinction is the difference between a working upgrade and silently
	// writing uncompressed 15 GB archives.
	CompressionLevel int
	// Progress is optional. See BackupProgress.
	Progress BackupProgress
}

// DefaultBackupConfig returns default backup configuration
// ResolveDir decides where backups are written.
//
// `configured` is the user's backup_dir setting; `dbPath` is the database file
// or directory. An absolute configured path wins outright. Anything else falls
// back to the historical behaviour -- a "backups" directory beside the database
// -- so an unset config behaves exactly as before.
//
// This exists because the same `if !filepath.IsAbs(...) { join(dir(dbPath)) }`
// was copy-pasted at five call sites (the organizer's auto-backup and four
func DefaultBackupConfig() BackupConfig {
	return BackupConfig{
		BackupDir:        "backups",
		MaxBackups:       10,
		MaxTotalBytes:    defaultMaxTotalBytes,
		Compression:      backup.CompressionGzip,
		CompressionLevel: gzip.BestCompression,
	}
}

// ResolveMaxTotalBytes turns the configured backup budget into the value
// enforceRetention expects.
//
// It translates between two DIFFERENT zero conventions, which is why it exists
// as a named function rather than an inline cast at each call site:
//
//	config value  0  -> "not configured", so the built-in default applies
//	config value <0  -> unlimited, matching MaxBackups' negative convention
//	config value >0  -> that many bytes
//
// BackupConfig.MaxTotalBytes uses 0 for UNLIMITED. Passing a config zero
// straight through would therefore turn "the operator never set this" into "keep
// archives without bound" -- the same shape of defect as
// chapter_consolidation_threshold_min, where an unset zero silently became a
// permanent behaviour change nobody chose. The translation is deliberate and
// belongs in exactly one place.
func ResolveMaxTotalBytes(configured int64) uint64 {
	switch {
	case configured < 0:
		return 0 // unlimited
	case configured == 0:
		return defaultMaxTotalBytes
	default:
		return uint64(configured)
	}
}

// defaultMaxTotalBytes caps retained archives at 40 GiB. Sized so that the
// production database (~16 GB compressed) keeps two full generations plus room
// for an incoming third, while leaving a 141 GB filesystem far from full.
const defaultMaxTotalBytes uint64 = 40 << 30

// backupSpaceMargin is the headroom required BEYOND the estimated archive size
// before a backup is allowed to start.
//
// It is not arbitrary padding. The database being archived is live: Pebble is
// still writing its WAL and running compactions on the same filesystem for the
// whole duration of the archive (20-25 minutes on production). Sizing the check
// at exactly the archive size would let the backup finish and still leave Pebble
// with nothing to write into, which is the failure this guard exists to prevent.
const backupSpaceMargin uint64 = 2 << 30

// diskStatsFn is a seam so tests can drive the guard without needing a real
// full filesystem. Production always uses library.Stats.
var diskStatsFn = library.Stats

// ErrInsufficientDiskSpace is returned when a backup would not fit.
//
// It is deliberately a normal error, not a panic or a fatal: every caller
// (notably organizer.autoBackup) already logs a failed backup and continues.
// Skipping a backup is a bad outcome; filling the disk and killing the database
// the backup was protecting is a far worse one.
var ErrInsufficientDiskSpace = errors.New("insufficient disk space for backup")

// dirSizeBytes sums the regular files under root.
//
// Used as the archive-size estimate. That is not pessimism: a Pebble database
// is mostly already-compressed SST data, and production measured a 16 GB
// database producing a ~15 GB gzip archive -- close enough to 1:1 that assuming
// compression will save the day is how the disk filled in the first place.
// Files that vanish mid-walk (Pebble compaction deletes SSTs constantly) are
// skipped rather than failing the estimate.
func dirSizeBytes(root string) (uint64, error) {
	var total uint64
	err := filepath.Walk(root, func(_ string, info os.FileInfo, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if info.Mode().IsRegular() {
			total += uint64(info.Size())
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return total, nil
}

// ensureSpaceForBackup refuses the backup unless the destination filesystem can
// hold the estimated archive plus backupSpaceMargin.
//
// Fails CLOSED when free space cannot be determined. That is the deliberate
// choice: this guard exists because writing blind is what killed production, so
// "I could not measure the disk" is treated as "do not write to it". The cost of
// being wrong is a skipped backup with a loud warning; the cost of the other
// direction is the outage this function was written for.
func ensureSpaceForBackup(destDir, sourceDir string) error {
	need, err := dirSizeBytes(sourceDir)
	if err != nil {
		return fmt.Errorf("%w: cannot size %s: %v", ErrInsufficientDiskSpace, sourceDir, err)
	}
	need += backupSpaceMargin

	_, free, err := diskStatsFn(destDir)
	if err != nil {
		return fmt.Errorf("%w: cannot determine free space on %s: %v", ErrInsufficientDiskSpace, destDir, err)
	}
	if free < need {
		return fmt.Errorf("%w: %s needs ~%s (archive %s + %s margin) but only %s is free",
			ErrInsufficientDiskSpace, destDir,
			formatBytes(need), formatBytes(need-backupSpaceMargin),
			formatBytes(backupSpaceMargin), formatBytes(free))
	}
	return nil
}

// formatBytes renders a byte count for operator-facing messages.
func formatBytes(n uint64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := uint64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// CreateBackup creates a compressed backup of the database
func CreateBackup(databasePath, databaseType string, config BackupConfig) (*BackupInfo, error) {
	// Ensure backup directory exists
	if err := os.MkdirAll(config.BackupDir, 0775); err != nil {
		return nil, fmt.Errorf("failed to create backup directory: %w", err)
	}

	// Resolve the codec FIRST -- before retention, which DELETES.
	//
	// This used to sit just above os.Create, justified as "failing here leaves
	// nothing behind". That was wrong: enforceRetention runs before it and has
	// already pruned archives by then. A single typo in backup_compression
	// therefore destroyed backup history on every attempt and never wrote a
	// replacement -- with the byte bound and production-sized archives, the
	// first attempt alone strips history to the one-archive floor, and the
	// organizer logs the result as a warning and carries on unprotected.
	// enforceRetention's own comment warns about exactly this ("If that new
	// write then fails"); a bad codec name made the failure certain.
	//
	// Nothing below this point may introduce a configuration error.
	codec, err := backup.ResolveCodec(config.Compression)
	if err != nil {
		return nil, err
	}
	if err := backup.ValidateLevel(codec, config.CompressionLevel); err != nil {
		return nil, err
	}

	// Retention runs BEFORE the write, not only after it.
	//
	// It used to run only on success (at the end of this function). That is
	// exactly backwards: when the disk is full the write fails, so the prune
	// that would have freed room never executed, and every retry refilled the
	// disk. Pruning first means a backup that only fits after retention can
	// actually be taken. incoming is passed so retention accounts for the
	// archive that is about to be written, not just the ones already there.
	incoming, sizeErr := dirSizeBytes(databasePath)
	if sizeErr != nil {
		incoming = 0
	}
	if err := enforceRetention(config.BackupDir, config.MaxBackups, config.MaxTotalBytes, incoming); err != nil {
		writerLog.Warn("backup pre-write retention failed: %s", logger.SanitizeLogValue(err.Error()))
	}

	// Refuse rather than filling the filesystem the live database writes to.
	if err := ensureSpaceForBackup(config.BackupDir, databasePath); err != nil {
		return nil, err
	}

	// Generate backup filename with timestamp
	timestamp := time.Now().Format("20060102_150405")
	backupFilename := fmt.Sprintf("audiobooks_%s_%s%s", databaseType, timestamp, codec.Extension())
	backupPath := filepath.Join(config.BackupDir, backupFilename)

	// Create backup file
	backupFile, err := os.Create(backupPath)
	if err != nil {
		return nil, fmt.Errorf("failed to create backup file: %w", err)
	}
	defer backupFile.Close()

	// Create the compression writer
	compWriter, err := codec.NewWriter(backupFile, config.CompressionLevel)
	if err != nil {
		os.Remove(backupPath)
		return nil, fmt.Errorf("failed to create %s writer: %w", codec.Name(), err)
	}
	defer compWriter.Close()

	// Create tar writer
	tarWriter := tar.NewWriter(compWriter)
	defer tarWriter.Close()

	// Add database files to archive
	if err := addToArchive(tarWriter, databasePath, databaseType, config.Progress); err != nil {
		os.Remove(backupPath) // Clean up on failure
		return nil, fmt.Errorf("failed to add files to archive: %w", err)
	}

	// Close writers to ensure all data is flushed
	if err := tarWriter.Close(); err != nil {
		return nil, fmt.Errorf("failed to close tar writer: %w", err)
	}
	if err := compWriter.Close(); err != nil {
		return nil, fmt.Errorf("failed to close %s writer: %w", codec.Name(), err)
	}
	if err := backupFile.Close(); err != nil {
		return nil, fmt.Errorf("failed to close backup file: %w", err)
	}

	// Get backup file info
	fileInfo, err := os.Stat(backupPath)
	if err != nil {
		return nil, fmt.Errorf("failed to stat backup file: %w", err)
	}

	// Calculate checksum
	checksum, err := calculateFileChecksum(backupPath, config.Progress)
	if err != nil {
		// Same cleanup as the archive phase: a stand-down abort (or a read
		// error) here must not leave an unverifiable archive behind.
		os.Remove(backupPath)
		return nil, fmt.Errorf("failed to calculate checksum: %w", err)
	}

	// Persist the checksum in a sidecar file next to the archive so a later
	// verified restore (StageRestore with Verify, ExtractStore) has something
	// durable to compare against.
	// Without this, BackupInfo.Checksum only ever existed in memory for the
	// duration of this call -- see TASK-306. A failed sidecar write is treated
	// as a failed backup (not a warning): a backup nobody can verify defeats
	// the purpose of computing a checksum at all, and half-succeeding here
	// would leave a fresh archive silently indistinguishable from a legacy one
	// that predates this feature.
	if err := writeChecksumSidecar(backupPath, checksum); err != nil {
		os.Remove(backupPath)
		return nil, fmt.Errorf("failed to persist checksum sidecar: %w", err)
	}

	info := &BackupInfo{
		Filename:     backupFilename,
		Path:         backupPath,
		Size:         fileInfo.Size(),
		Checksum:     checksum,
		DatabaseType: databaseType,
		CreatedAt:    time.Now(),
	}

	// Clean up old backups
	if err := enforceRetention(config.BackupDir, config.MaxBackups, config.MaxTotalBytes, 0); err != nil {
		// Log error but don't fail the backup
		writerLog.Warn("backup failed to clean up old backups: %s", logger.SanitizeLogValue(err.Error()))
	}

	return info, nil
}

// CreateBackupWithCheckpoint creates a consistent PebbleDB backup via
// Checkpoint(destDir) instead of a live filepath.Walk. The Checkpoint API
// flushes all in-flight writes and hard-links SST files into destDir, so the
// archive is always internally consistent. Falls back to CreateBackup (live
// walk) if the store does not implement Checkpointable (e.g. in tests).
//
// dbSourcePath is the original database path. Its basename is used as the root
// entry in the tar archive so that restoring the archive recreates a directory
// named after the source DB (e.g. "audiobooks.pebble/") rather than the random
// checkpoint temp-dir name ("pebble-checkpoint-XYZ/").
func CreateBackupWithCheckpoint(store Checkpointable, dbSourcePath, databaseType string, config BackupConfig) (*BackupInfo, error) {
	// Same rule as CreateBackup: a configuration error must be detected before
	// anything destructive or expensive happens. This path prunes archives AND
	// hard-links the entire database before it ever delegates, so discovering a
	// bad codec name at the end would waste both.
	codec, cerr := backup.ResolveCodec(config.Compression)
	if cerr != nil {
		return nil, cerr
	}
	if cerr := backup.ValidateLevel(codec, config.CompressionLevel); cerr != nil {
		return nil, cerr
	}

	if err := os.MkdirAll(config.BackupDir, 0775); err != nil {
		return nil, fmt.Errorf("create backup dir: %w", err)
	}

	// Retention MUST run before the space check, not after it.
	//
	// This is the production path (Pebble), and getting the order wrong here
	// made the space guard a one-way door. Observed in production on
	// 2026-08-29: the guard correctly refused a backup ("needs ~32.3 GiB but
	// only 758.6 MiB is free") and so kept the database alive -- but because
	// the refusal happened before retention, the 101 GB of old archives that
	// caused the shortage were never pruned. The system was stable and
	// permanently stuck: every subsequent attempt refused for the same reason,
	// and nothing could free the space except a human with rm.
	//
	// CreateBackup below already prunes before its own write, but on this path
	// it is never reached. A second call there is harmless -- retention finds
	// nothing over budget the second time.
	incoming, sizeErr := dirSizeBytes(dbSourcePath)
	if sizeErr != nil {
		incoming = 0
	}
	if err := enforceRetention(config.BackupDir, config.MaxBackups, config.MaxTotalBytes, incoming); err != nil {
		writerLog.Warn("backup pre-checkpoint retention failed: %s", logger.SanitizeLogValue(err.Error()))
	}

	// Checked here as well as in CreateBackup below. The checkpoint itself is
	// cheap (Checkpoint hard-links SSTs, it does not copy them), but running it
	// on a filesystem that cannot hold the resulting archive means doing the
	// flush and the link work only to fail at the write. Checking first also
	// keeps the failure message about the real cause -- free space -- rather
	// than surfacing as an opaque checkpoint error.
	if err := ensureSpaceForBackup(config.BackupDir, dbSourcePath); err != nil {
		return nil, err
	}

	// Stage the checkpoint on the DATABASE's filesystem, never in BackupDir.
	//
	// Checkpoint is only cheap because it hard-links SSTs, and a hard link
	// cannot cross a filesystem. Pebble's vfs.LinkOrCopy does not fail on
	// EXDEV; it silently falls back to a full byte copy, with no progress
	// callback, because Checkpoint is opaque to us. Production moved the
	// database onto its own ZFS dataset (.appdata) on 2026-09-09 while
	// BackupDir stayed on the library dataset, so from then on every
	// checkpoint copied ~14 GB in silence. On 2026-09-22 that took 6m49s, the
	// registry watchdog correctly cancelled the library.scan the backup ran
	// inside, and auto-organize failed for 5,790 books.
	stagingRoot := checkpointStagingRoot(dbSourcePath)
	if err := os.MkdirAll(stagingRoot, 0o775); err != nil {
		return nil, fmt.Errorf("create checkpoint staging dir: %w", err)
	}
	sweepStaleCheckpoints(stagingRoot, config.BackupDir, time.Now())

	// Refuse rather than let Pebble copy. A backup that fails in milliseconds
	// costs one missed pre-organize backup (autoBackup logs it and organize
	// proceeds); a silent 14 GB copy costs the whole scan.
	if err := ensureSameDevice(stagingRoot, dbSourcePath); err != nil {
		return nil, err
	}

	runDir, err := os.MkdirTemp(stagingRoot, "run-*")
	if err != nil {
		return nil, fmt.Errorf("create checkpoint run dir: %w", err)
	}
	defer os.RemoveAll(runDir)

	// Checkpoint straight into <runDir>/<db basename>, so archive entries carry
	// the database's own name ("audiobooks.pebble/...") and restore recreates
	// it. Pebble requires the destination not to exist; runDir is fresh, so it
	// does not.
	base := filepath.Base(dbSourcePath)
	if base == "" || base == "." || base == string(filepath.Separator) {
		base = "database"
	}
	cpDir := filepath.Join(runDir, base)

	// Bracket the checkpoint rather than reporting inside it: Checkpoint() is
	// opaque to us, so a stamp during it would be a guess. Bracketing still
	// tells the caller which phase is running when it goes quiet, which is the
	// difference between "the backup is hung" and "the backup is hung IN THE
	// CHECKPOINT". The callback's error is honored: it is the caller's
	// cancellation checkpoint, and a run canceled before the checkpoint must
	// not start one.
	if config.Progress != nil {
		if perr := config.Progress(PhaseCheckpoint, 0, 0); perr != nil {
			return nil, perr
		}
	}
	if err := store.Checkpoint(cpDir); err != nil {
		return nil, fmt.Errorf("pebble checkpoint: %w", err)
	}
	if config.Progress != nil {
		if perr := config.Progress(PhaseCheckpoint, 1, 0); perr != nil {
			return nil, perr
		}
	}

	return CreateBackup(cpDir, databaseType, config)
}

// checkpointStagingDirName is the directory, beside the database, that holds
// anything else.
const checkpointStagingDirName = ".backup-staging"

// staleCheckpointAge is how old a leftover checkpoint must be before the sweep
// removes it. A healthy backup finishes in well under an hour and removes its
// own staging; anything older was orphaned by a crash or a kill. Leftovers are
// not free: a same-device checkpoint's hard links pin SSTs that compaction has
// since deleted, and a legacy one in BackupDir is a full 14 GB copy.
const staleCheckpointAge = 24 * time.Hour

// checkpointSweepLog routes the sweep through internal/logger (the
// log-injection barrier) rather than adding direct slog calls.
var checkpointSweepLog = logger.New("backup.checkpoint-sweep")

// writerLog is the writer's and its retention's log (internal/logger, so every
// value passes the log-injection barrier).
var writerLog = logger.New("backup.legacy-writer")

// deviceIDFn is swapped by tests to simulate a cross-device layout.
var deviceIDFn = deviceID

// ErrCheckpointCrossDevice reports that the checkpoint staging directory and
// the database are on different filesystems, where Pebble would silently copy
// the whole database instead of hard-linking it.
var ErrCheckpointCrossDevice = errors.New("checkpoint staging is not on the database's filesystem")

// checkpointStagingRoot returns the staging root for a database path: a
// sibling of the database directory, so it shares the database's filesystem
// in any layout where the database's PARENT is on that filesystem (production:
// the parent is the .appdata dataset mount).
func checkpointStagingRoot(dbSourcePath string) string {
	return filepath.Join(filepath.Dir(filepath.Clean(dbSourcePath)), checkpointStagingDirName)
}

// ensureSameDevice returns ErrCheckpointCrossDevice when staging and the
// database sit on different devices. An unknown device (a platform with no
// st_dev) passes: the guard exists to catch a known-bad layout, not to refuse
// backups wherever it cannot see.
func ensureSameDevice(stagingRoot, dbSourcePath string) error {
	sDev, sOK, err := deviceIDFn(stagingRoot)
	if err != nil {
		return fmt.Errorf("checkpoint staging device: %w", err)
	}
	dDev, dOK, err := deviceIDFn(dbSourcePath)
	if err != nil {
		return fmt.Errorf("database device: %w", err)
	}
	if sOK && dOK && sDev != dDev {
		return fmt.Errorf("%w: staging %s is device %d, database %s is device %d; "+
			"hard links would fail and Pebble would copy the entire database with no progress",
			ErrCheckpointCrossDevice, stagingRoot, sDev, dbSourcePath, dDev)
	}
	return nil
}

// sweepStaleCheckpoints removes orphaned checkpoints older than
// staleCheckpointAge: run dirs in the staging root, and the legacy
// "pebble-checkpoint-*" dirs that older builds staged inside backupDir. Both
// are matched by exact shape and must be directories; nothing else in either
// place is touched. Failures are logged, never returned: a leftover costs
// space, and refusing the backup over it would cost the backup.
func sweepStaleCheckpoints(stagingRoot, backupDir string, now time.Time) {
	sweep := func(dir, prefix string) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, e := range entries {
			if !e.IsDir() || !strings.HasPrefix(e.Name(), prefix) {
				continue
			}
			info, err := e.Info()
			if err != nil || now.Sub(info.ModTime()) < staleCheckpointAge {
				continue
			}
			p := filepath.Join(dir, e.Name())
			if err := os.RemoveAll(p); err != nil {
				checkpointSweepLog.Warn("could not remove stale checkpoint %s: %s", p, logger.SanitizeLogValue(err.Error()))
				continue
			}
			checkpointSweepLog.Info("removed stale checkpoint %s (age %s)", p, now.Sub(info.ModTime()).Truncate(time.Minute))
		}
	}
	sweep(stagingRoot, "run-")
	sweep(backupDir, "pebble-checkpoint-")
}

// ErrChecksumMismatch is returned by ExtractStore and StageRestore when the
// backup archive's current SHA-256 does not match the checksum recorded in
// its sidecar at creation time -- i.e. the archive has been corrupted,
// writeChecksumSidecar atomically (temp file + rename) writes the
// sha256sum(1)-formatted checksum line for backupPath, so a crash mid-write
// can never leave a partial sidecar that silently fails every future
// verification.
func writeChecksumSidecar(backupPath, checksum string) error {
	sidecar := sidecarPath(backupPath)
	tmp, err := os.CreateTemp(filepath.Dir(backupPath), filepath.Base(sidecar)+".tmp-*")
	if err != nil {
		return fmt.Errorf("failed to create checksum sidecar temp file: %w", err)
	}
	tmpPath := tmp.Name()
	// sha256sum(1) format: "<hex>  <basename>\n" -- two spaces between the
	// digest and the filename is the tool's own convention, not a typo.
	line := fmt.Sprintf("%s  %s\n", checksum, filepath.Base(backupPath))
	if _, werr := tmp.WriteString(line); werr != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return fmt.Errorf("failed to write checksum sidecar: %w", werr)
	}
	if cerr := tmp.Close(); cerr != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("failed to close checksum sidecar: %w", cerr)
	}
	if rerr := os.Rename(tmpPath, sidecar); rerr != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("failed to install checksum sidecar: %w", rerr)
	}
	return nil
}

// ListBackups returns the archives in backupDir WITHOUT computing checksums.
//
// Checksumming used to happen here, unconditionally, for every archive on every
// call -- and nothing read the result. That made an O(bytes-on-disk) read the
// price of merely LISTING files, which is O(entries) work everywhere else in
// this codebase.
//
// It was not a theoretical cost. Measured on production 2026-08-29 with ~16 GB
// of archives, GET /api/v1/backup/list did not return within two minutes. Worse,
// enforceRetention calls this on EVERY backup, so each run hashed the entire
// backup directory before it could decide anything: with 101 GB of archives
// present, the auto-backup that logged "failed after 18m38s" spent essentially
// all of that time hashing files in order to report a disk-space refusal it
// could have made instantly.
//
// Callers that genuinely need checksums ask for them explicitly via
// ListBackupsWithChecksums. Verification is a deliberate act; listing is not.
func ListBackups(backupDir string) ([]BackupInfo, error) {
	return listBackups(backupDir, false)
}

// ListBackupsWithChecksums is ListBackups plus a SHA-256 for each archive.
//
// This READS EVERY BYTE of every archive in the directory. At the sizes this
// application produces (~15 GB per archive) that is minutes of I/O, so it
// belongs behind an explicit request from someone who wants integrity
// verification -- never on a listing or a retention path.
func ListBackupsWithChecksums(backupDir string) ([]BackupInfo, error) {
	return listBackups(backupDir, true)
}

func listBackups(backupDir string, withChecksums bool) ([]BackupInfo, error) {
	var backups []BackupInfo

	entries, err := os.ReadDir(backupDir)
	if err != nil {
		if os.IsNotExist(err) {
			return backups, nil // No backups directory yet
		}
		return nil, fmt.Errorf("failed to read backup directory: %w", err)
	}

	for _, entry := range entries {
		// Every supported extension, not just the one currently configured.
		//
		// This single predicate is what listing, RETENTION (enforceRetention
		// calls ListBackups) and the organizer's freshness check all share. If
		// it recognised only .tar.gz, switching the setting to zstd would make
		// every new archive invisible to retention -- so nothing would ever be
		// pruned and the archives would grow without bound. That is the exact
		// shape of the 2026-08-29 outage, where archives filled the filesystem
		// the live database writes its WAL to and the process died in a restart
		// loop for hours. A format switch must never disarm retention.
		if entry.IsDir() || !hasArchiveExtension(entry.Name()) {
			continue
		}

		info, err := entry.Info()
		if err != nil {
			continue
		}

		backupPath := filepath.Join(backupDir, entry.Name())
		var checksum string
		if withChecksums {
			checksum, _ = calculateFileChecksum(backupPath, nil)
		}

		// Parse database type from filename
		dbType := "unknown"
		if strings.Contains(entry.Name(), "_pebble_") {
			dbType = "pebble"
		} else if strings.Contains(entry.Name(), "_sqlite_") {
			dbType = "sqlite"
		}

		backups = append(backups, BackupInfo{
			Filename:     entry.Name(),
			Path:         backupPath,
			Size:         info.Size(),
			Checksum:     checksum,
			DatabaseType: dbType,
			CreatedAt:    info.ModTime(),
		})
	}

	return backups, nil
}

// DeleteBackupIn deletes the backup named filename found in backupDir, plus
// its checksum sidecar if one exists.
//
// filename is used only as a LOOKUP KEY against a directory listing, never
// joined directly into a filesystem path, as StageRestore's lookupArchive
// does (CodeQL go/path-injection: sanitizing filename is not a credited
// barrier in this repo -- library.SanitizeFilename, library.SecureJoin,
// filepath.Base and prefix checks were measured against PR #3183 -- only
// resolving it against os.ReadDir's results is).
func DeleteBackupIn(backupDir, filename string) error {
	entries, err := os.ReadDir(backupDir)
	if err != nil {
		return fmt.Errorf("failed to delete backup: %w", err)
	}

	var archiveEntry, sidecarEntry os.DirEntry
	sidecarName := filename + ".sha256"
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		switch e.Name() {
		case filename:
			archiveEntry = e
		case sidecarName:
			sidecarEntry = e
		}
	}
	if archiveEntry == nil {
		return fmt.Errorf("failed to delete backup: %w", os.ErrNotExist)
	}

	if err := os.Remove(filepath.Join(backupDir, archiveEntry.Name())); err != nil {
		return fmt.Errorf("failed to delete backup: %w", err)
	}

	// Best-effort: an orphaned sidecar is inert (hasArchiveExtension never
	// matches ".sha256", so it can never be mistaken for a backup by listing
	// or retention), but leaving it behind is untidy and a sidecar delete
	// failure here must not turn a successful archive delete into a reported
	// failure. Nothing to do if the archive never had a sidecar (a legacy
	// backup, or verify was never requested for it).
	if sidecarEntry != nil {
		sidecarPath := filepath.Join(backupDir, sidecarEntry.Name())
		if err := os.Remove(sidecarPath); err != nil && !os.IsNotExist(err) {
			writerLog.Warn("backup failed to delete checksum sidecar %s: %s",
				logger.SanitizeLogValue(sidecarEntry.Name()), logger.SanitizeLogValue(err.Error()))
		}
	}
	return nil
}

// addToArchive adds a database path to a tar archive
func addToArchive(tarWriter *tar.Writer, path, dbType string, progress BackupProgress) error {
	// Check if path is a directory (PebbleDB) or file (SQLite)
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("failed to stat database path: %w", err)
	}

	// filesDone/bytesDone are the forward-progress evidence handed to the
	// caller. They only advance when a file has actually been written into the
	// archive, which is the whole point — see BackupProgress.
	filesDone := 0
	var bytesDone int64

	if info.IsDir() {
		// PebbleDB - archive entire directory
		root := path
		return filepath.Walk(root, func(file string, fi os.FileInfo, err error) error {
			if err != nil {
				return err
			}

			// Validate that the file really lies within the root directory.
			sp, err := library.Validate(root, file)
			if err != nil {
				return fmt.Errorf("safepath validation failed for %q: %w", file, err)
			}

			// Create tar header
			header, err := tar.FileInfoHeader(fi, fi.Name())
			if err != nil {
				return err
			}

			// Use a sanitized, relative path in the archive that does not contain
			// any parent-traversal components.
			relPath, err := filepath.Rel(root, sp.String())
			if err != nil {
				return err
			}
			relPath = filepath.Clean(relPath)
			if relPath == "." {
				header.Name = filepath.ToSlash(filepath.Base(root))
			} else {
				// header.Name must use forward slashes per TAR spec
				header.Name = filepath.ToSlash(filepath.Join(filepath.Base(root), relPath))
			}

			// Write header
			if err := tarWriter.WriteHeader(header); err != nil {
				return err
			}

			// Write file content if not a directory
			if !fi.IsDir() {
				f, err := os.Open(file)
				if err != nil {
					return err
				}
				defer f.Close()

				written, err := io.Copy(tarWriter, f)
				if err != nil {
					return err
				}
				filesDone++
				bytesDone += written
				if progress != nil {
					if perr := progress(PhaseArchive, filesDone, bytesDone); perr != nil {
						return perr
					}
				}
			}

			return nil
		})
	} else {
		// SQLite - archive single file
		header, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		header.Name = filepath.Base(path)

		if err := tarWriter.WriteHeader(header); err != nil {
			return err
		}

		file, err := os.Open(path)
		if err != nil {
			return err
		}
		defer file.Close()

		written, err := io.Copy(tarWriter, file)
		if err != nil {
			return err
		}
		filesDone++
		bytesDone += written
		if progress != nil {
			if perr := progress(PhaseArchive, filesDone, bytesDone); perr != nil {
				return perr
			}
		}
		return nil
	}
}

// calculateFileChecksum calculates SHA256 checksum of a file
func calculateFileChecksum(path string, progress BackupProgress) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()

	hash := sha256.New()
	if progress == nil {
		if _, err := io.Copy(hash, file); err != nil {
			return "", err
		}
		return hex.EncodeToString(hash.Sum(nil)), nil
	}

	// Hash in chunks so the caller keeps hearing from us. On production this
	// reads a 14 GB archive, long enough on its own to trip a 5-minute
	// progress watchdog if it were a single opaque io.Copy.
	const checksumChunk = 32 << 20 // 32 MiB
	var done int64
	buf := make([]byte, checksumChunk)
	for {
		n, readErr := file.Read(buf)
		if n > 0 {
			if _, werr := hash.Write(buf[:n]); werr != nil {
				return "", werr
			}
			done += int64(n)
			if perr := progress(PhaseChecksum, 0, done); perr != nil {
				return "", perr
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return "", readErr
		}
	}

	return hex.EncodeToString(hash.Sum(nil)), nil
}

// enforceRetention removes old archives until both the count bound
// (maxBackups) and the total-size bound (maxTotalBytes) are satisfied,
// oldest first. incomingBytes is the size of an archive about to be written,
// so a pre-write call reserves room for it; pass 0 after the write.
func enforceRetention(backupDir string, maxBackups int, maxTotalBytes, incomingBytes uint64) error {
	backups, err := ListBackups(backupDir)
	if err != nil {
		return err
	}

	// Oldest first -- the deletion order.
	sort.SliceStable(backups, func(a, b int) bool {
		return backups[a].CreatedAt.Before(backups[b].CreatedAt)
	})

	var total uint64
	for _, b := range backups {
		if b.Size > 0 {
			total += uint64(b.Size)
		}
	}

	// overBudget reports whether the archives remaining from index i onward
	// still violate either bound, counting the archive about to be written.
	//
	// The two bounds use DIFFERENT zero conventions, and that asymmetry is
	// deliberate rather than an oversight:
	//
	//   - maxBackups == 0 means "keep none" (delete every archive). This is
	//     pre-existing behaviour that TestCreateBackupMaxBackupsZero pins, so
	//     it is preserved; a NEGATIVE value means unlimited. The old
	//     implementation computed len(backups)-maxBackups as a loop bound, so a
	//     negative value indexed past the slice -- unlimited now short-circuits
	//     instead of panicking.
	//   - maxTotalBytes == 0 means unlimited, the ordinary Go zero-value
	//     convention for a newly added optional bound. Making it mean "keep no
	//     bytes" would turn every BackupConfig literal that predates this field
	//     into a silent delete-everything.
	// `remaining` is the number of archives ACTUALLY still on disk, which is not
	// the same as the loop index. A delete can fail -- the backup directory now
	// lives outside the application's own tree, where a sticky bit or foreign
	// ownership can make an archive unremovable by the service account. Deriving
	// `remaining` from the loop index would count such a file as freed, so
	// retention would stop early believing it had reclaimed a slot it had not,
	// and the count bound would drift permanently out of step with the disk.
	overBudget := func(remaining int) bool {
		if maxBackups >= 0 && remaining+boolToInt(incomingBytes > 0) > maxBackups {
			return true
		}
		if maxTotalBytes > 0 && total+incomingBytes > maxTotalBytes {
			return true
		}
		return false
	}

	// The byte bound can demand more room than deleting everything provides.
	// Production, measured 2026-08-29: a 30.3 GiB incoming archive against a
	// 40 GiB budget leaves 9.7 GiB of headroom, and every existing archive is
	// ~15 GB -- so `overBudget` stays true after each deletion and the loop
	// runs to the end, destroying the entire backup history to make room for
	// one new archive. If that new write then fails (which is exactly the
	// situation retention is being asked to rescue), the result is ZERO
	// backups.
	//
	// So the last archive is a floor, not a candidate. Retention exists to stop
	// backups consuming the disk; it must never be the thing that leaves the
	// database with no backup at all. An over-budget state with one archive
	// left is reported and kept rather than "resolved" by deleting it.
	//
	// maxBackups == 0 is the one exception: that means "keep none" explicitly,
	// and TestCreateBackupMaxBackupsZero pins it.
	floor := 1
	if maxBackups == 0 {
		floor = 0
	}

	remaining := len(backups)
	for i := 0; i < len(backups)-floor && overBudget(remaining); i++ {
		if err := os.Remove(backups[i].Path); err != nil {
			// Deliberately do NOT decrement `remaining` or `total`: the archive
			// is still occupying the directory and the budget.
			writerLog.Warn("backup failed to delete old backup %s: %s", logger.SanitizeLogValue(backups[i].Filename), logger.SanitizeLogValue(err.Error()))
			continue
		}
		// Best-effort, same as DeleteBackupIn: an orphaned sidecar cannot be
		// mistaken for a backup (hasArchiveExtension never matches ".sha256"),
		// so a failure here does not affect the budget accounting above.
		if err := os.Remove(sidecarPath(backups[i].Path)); err != nil && !os.IsNotExist(err) {
			writerLog.Warn("backup retention failed to delete checksum sidecar of %s: %s",
				logger.SanitizeLogValue(backups[i].Filename), logger.SanitizeLogValue(err.Error()))
		}
		remaining--
		if backups[i].Size > 0 {
			total -= uint64(backups[i].Size)
		}
		writerLog.Info("backup retention removed old archive %s (size %d, remaining_bytes %d)",
			logger.SanitizeLogValue(backups[i].Filename), backups[i].Size, total)
	}

	// Say so plainly. A silent "retention ran" hides the fact that the bound is
	// unsatisfiable, which is a configuration problem a human has to resolve --
	// either a larger budget or a backup directory that is not on the database's
	// own filesystem.
	if floor > 0 && len(backups) > 0 && overBudget(remaining) {
		writerLog.Warn("backup retention cannot satisfy its budget without deleting the last archive; keeping it (max_total_bytes %d, incoming_bytes %d, retained_bytes %d)",
			maxTotalBytes, incomingBytes, total)
	}

	return nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// archiveExtensions are every suffix a backup archive can carry. ListBackups
// matches against all of them so archives written by an older build, or under a
// since-changed setting, stay visible and restorable.
func archiveExtensions() []string {
	return []string{".tar.gz", ".tar.zst", ".tar"}
}

// archiveNamePrefix is the prefix CreateBackup gives every archive it writes.
const archiveNamePrefix = "audiobooks_"

// hasArchiveExtension reports whether name is an archive THIS PROGRAM wrote.
//
// Both halves matter. The suffix alone is not enough: backup_dir is an
// operator-settable absolute path that may be a shared directory, and ".tar" is
// one of the most common suffixes there is. ListBackups feeds enforceRetention,
// which DELETES, and the organizer's freshness check, which SUPPRESSES backups
// -- so a loose predicate has two distinct harms. A stray "nightly-etc.tar"
// would become a deletion target, and merely being recent would make
// newestBackupAge report the library as freshly backed up and skip the real
// backup, logging a healthy-looking line while protection quietly stopped.
//
// Requiring the prefix keeps the rule to files this code is responsible for.
func hasArchiveExtension(name string) bool {
	if !strings.HasPrefix(name, archiveNamePrefix) {
		return false
	}
	for _, ext := range archiveExtensions() {
		if strings.HasSuffix(name, ext) {
			return true
		}
	}
	return false
}
