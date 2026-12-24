// file: core/updater/apply.go
// guid: 0e5b7d94-2a16-4c83-9f0d-b8a43c61e7d5

package updater

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/falkcorp/mediacore/tasks"
)

// swapKind is the Restarter reason of an apply; rollbackKind of a rollback.
const (
	restartReasonApply    = "updater.apply"
	restartReasonRollback = "updater.rollback"
)

// releaseFor returns the release tagged tag. A source that can look a tag up
// (TagSource) is asked directly; any other source can only offer its latest
// release, which must be that tag.
func (u *Updater) releaseFor(ctx context.Context, tag string) (Release, error) {
	if ts, ok := u.source.(TagSource); ok {
		rel, err := ts.Release(ctx, tag)
		if err != nil {
			return Release{}, err
		}
		return rel, nil
	}
	rel, err := u.source.Latest(ctx, canonicalChannel(u.settings().Channel))
	if err != nil {
		return Release{}, err
	}
	if got, ok := canonicalVersion(rel.Version); !ok || got != tag {
		return Release{}, fmt.Errorf("%w: %s", ErrReleaseNotFound, tag)
	}
	return rel, nil
}

// assetFor is the release's asset for this platform, or ErrNoAsset naming the
// file looked for.
func (u *Updater) assetFor(rel Release) (Asset, error) {
	if a := u.assetOf(rel); a != nil {
		return *a, nil
	}
	return Asset{}, fmt.Errorf("%w (looking for %s)", ErrNoAsset, u.opts.AssetName(rel, goos(), goarch()))
}

// Bounds on one download. DownloadIdleTimeout is how long the transfer may
// make no progress (from the request, then between reads) before it is
// abandoned; DownloadMaxDuration bounds the whole transfer, sized so the
// 512 MiB cap can still arrive over a slow link. HEAD's 30 s whole-request
// client timeout is not what bounds a download here: the gin adapter binds
// that client itself, and everything else is bounded by these two.
const (
	DownloadIdleTimeout = 30 * time.Second
	DownloadMaxDuration = 15 * time.Minute
)

// errStalled is the cause a download is cancelled with when no byte arrived
// within the idle timeout.
var errStalled = errors.New("no data received within the idle timeout")

// idleReader resets timer on every read that returns data, so a body that
// keeps arriving is never cut off and one that stalls is cancelled.
type idleReader struct {
	r     io.Reader
	timer *time.Timer
	idle  time.Duration
}

func (i *idleReader) Read(p []byte) (int, error) {
	n, err := i.r.Read(p)
	if n > 0 {
		i.timer.Reset(i.idle)
	}
	return n, err
}

// download streams asset into path (mode 0755) capped at limit bytes and
// returns the bytes written. An oversize or short transfer, a body whose
// SHA-256 is not the asset's (when the source vouched for one), or any failure,
// deletes path (HEAD also deleted `.new` on a failed write); the digest is
// checked here, before the caller's self-test executes the file. The transfer
// runs under DownloadMaxDuration and DownloadIdleTimeout: a source's Open and
// body reads must honour the context they are given, as net/http's do.
func (u *Updater) download(ctx context.Context, a Asset, path string, limit int64) (int64, error) {
	if a.Size > limit {
		return 0, fmt.Errorf("%w: the asset is %d bytes, the cap is %d", ErrOversize, a.Size, limit)
	}
	want, err := wantDigest(a)
	if err != nil {
		return 0, err
	}
	ctx, cancelTotal := context.WithTimeout(ctx, u.maxDuration)
	defer cancelTotal()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	idle := time.AfterFunc(u.idleTimeout, func() { cancel(errStalled) })
	defer idle.Stop()
	fail := func(err error) error {
		if errors.Is(context.Cause(ctx), errStalled) {
			err = fmt.Errorf("%w (%w after %s)", err, errStalled, u.idleTimeout)
		}
		return fmt.Errorf("%w: %w", ErrDownloadFailed, err)
	}
	rc, size, err := u.source.Open(ctx, a)
	if err != nil {
		return 0, fail(err)
	}
	defer func() { _ = rc.Close() }()
	if size > limit {
		return 0, fmt.Errorf("%w: the asset is %d bytes, the cap is %d", ErrOversize, size, limit)
	}
	// One byte past the cap is read so a body that runs over is told apart from
	// one that ends exactly at it. Every byte written is hashed on the way.
	h := sha256.New()
	body := io.TeeReader(&idleReader{r: io.LimitReader(rc, limit+1), timer: idle, idle: u.idleTimeout}, h)
	n, err := writeExecutable(path, body)
	if err != nil {
		return n, fail(err)
	}
	switch {
	case n > limit:
		u.removeQuietly(path)
		return n, fmt.Errorf("%w: the body ran past %d bytes", ErrOversize, limit)
	case size >= 0 && n != size:
		u.removeQuietly(path)
		return n, fmt.Errorf("%w: received %d of %d bytes", ErrDownloadFailed, n, size)
	}
	if want != nil {
		if got := h.Sum(nil); subtle.ConstantTimeCompare(got, want) != 1 {
			u.removeQuietly(path)
			return n, fmt.Errorf("%w: %s hashes to %x, the source published %x", ErrChecksumMismatch, a.Name, got, want)
		}
	}
	u.metrics.Downloaded(ctx, n)
	return n, nil
}

// wantDigest is the asset's published SHA-256, nil when the source vouched for
// none, and ErrChecksumMismatch for a digest that is not 64 hex digits: a
// malformed digest refuses the download rather than skipping the check.
func wantDigest(a Asset) ([]byte, error) {
	if a.SHA256 == "" {
		return nil, nil
	}
	d, err := hex.DecodeString(a.SHA256)
	if err != nil || len(d) != sha256.Size {
		return nil, fmt.Errorf("%w: %s carries a malformed SHA-256", ErrChecksumMismatch, a.Name)
	}
	return d, nil
}

// removeQuietly deletes path; a file already gone is not worth a word.
func (u *Updater) removeQuietly(path string) {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		u.logf(slog.LevelWarn, "could not remove a partial file", "file", filepath.Base(path), "err", err)
	}
}

// Apply installs the release version names ("" = the release the last check
// offered) in place of the running binary and asks the Restarter for the
// restart onto it: HEAD's raw-asset download and rename swap with the
// hotfix's rules, the max_download cap and the --version-json self-test as
// the two R2 additions, and the asset's SHA-256 checked when the source
// publishes one (05-updater 5U.4). It is called only from the
// core.updater.apply task body, which no schedule starts.
//
// Every refusal happens before anything is downloaded; a failure after the
// download deletes <exe>.new; a swap that fails after its first rename puts
// <exe> back.
func (u *Updater) Apply(rc *tasks.RC, version string) error {
	ctx := rc.Context()
	if err := u.install(ctx, rc.Phase, version, true); err != nil {
		return err
	}
	end := rc.Phase("restart")
	defer end()
	// The task is uninterruptible from the first rename: a cancel from here on
	// must not stop the restart onto the binary that is now in place.
	if err := u.d.Restarter.Restart(context.WithoutCancel(ctx), restartReasonApply); err != nil {
		return fmt.Errorf("the update was applied but the restart failed (the process keeps running the old code until it is restarted): %w", err)
	}
	return nil
}

// install is Apply's pipeline, up to and including the swap and the status
// update. needRestarter is true for Apply, which must be able to restart
// before it replaces anything.
func (u *Updater) install(ctx context.Context, phase func(string) func(), version string, needRestarter bool) error {
	set := u.settings()
	fail := func(outcome string, err error) error {
		u.metrics.Apply(ctx, outcome)
		return err
	}
	switch {
	case set.Mode < ModeCheck:
		return fail("refused", ErrDisabled)
	case needRestarter && u.d.Restarter == nil:
		return fail("refused", ErrNoRestarter)
	}

	end := phase("preconditions")
	tgt, err := u.Prepare(version)
	if err != nil {
		end()
		return fail("refused", err)
	}
	exe, err := u.executablePath()
	if err != nil {
		end()
		return fail("refused", fmt.Errorf("executable path: %w", err))
	}
	if err := u.probeWritable(); err != nil {
		end()
		u.markNotWritable()
		return fail("binary_not_writable", err)
	}
	if err := u.checkSwapSlot(); err != nil {
		end()
		return fail("refused", err)
	}
	end()

	end = phase("download")
	rel, err := u.releaseFor(ctx, tgt.Version)
	if err != nil {
		end()
		return fail("refused", fmt.Errorf("release %s: %w", tgt.Version, err))
	}
	asset, err := u.assetFor(rel)
	if err != nil {
		end()
		return fail("refused", err)
	}
	u.logf(slog.LevelInfo, "downloading update", "version", tgt.Version, "asset", asset.Name)
	newPath := exe + ".new"
	if _, err := u.download(ctx, asset, newPath, set.maxDownload()); err != nil {
		end()
		u.logf(slog.LevelWarn, "update download failed", "version", tgt.Version, "err", err)
		if errors.Is(err, ErrChecksumMismatch) {
			return fail("checksum_failed", err)
		}
		return fail("download_failed", err)
	}
	end()

	if !u.skipSelfTest {
		end = phase("selftest")
		if err := selfTest(ctx, newPath, u.opts.AppID, tgt.Version); err != nil {
			end()
			u.removeQuietly(newPath)
			u.logf(slog.LevelWarn, "update self-test failed", "version", tgt.Version, "err", err)
			return fail("selftest_failed", err)
		}
		end()
	}

	end = phase("swap")
	// Again just before the rename: a restore or reset staged while the release
	// downloaded must still find the binary that staged it.
	if err := u.checkSwapSlot(); err != nil {
		end()
		u.removeQuietly(newPath)
		return fail("refused", err)
	}
	if err := ctx.Err(); err != nil {
		end()
		u.removeQuietly(newPath)
		return fail("refused", err)
	}
	if err := u.swap(exe, newPath); err != nil {
		end()
		return fail("swap_failed", err)
	}
	end()
	u.metrics.Apply(ctx, "applied")
	u.logf(slog.LevelInfo, "update applied", "from", u.version, "to", tgt.Version)
	st := u.Status()
	st.PreviousKept, st.LastError = u.version, ""
	u.setStatus(st)
	return nil
}

// CheckWritable is the apply and rollback routes' local precondition: it
// probes the executable's directory as the task does before it downloads or
// renames anything, records binary_not_writable on the status when the probe
// fails (the core.updater component goes Degraded), and returns
// ErrBinaryNotWritable. It writes and removes only the probe file. The routes
// answer it before a run exists, so a binary the service cannot replace (a
// root-owned /usr/local/bin under a service user) is refused cleanly instead of
// becoming a failed run; the task repeats the probe.
func (u *Updater) CheckWritable() error {
	if err := u.probeWritable(); err != nil {
		u.markNotWritable()
		return err
	}
	return nil
}

// markNotWritable records binary_not_writable on the status.
func (u *Updater) markNotWritable() {
	st := u.Status()
	st.DisabledReason = "binary_not_writable"
	u.setStatus(st)
}

// swap moves exe to exe.prev and newPath to exe. On failure the running
// binary is left at exe.
func (u *Updater) swap(exe, newPath string) error {
	prevPath := exe + ".prev"
	if err := u.renameFile(exe, prevPath); err != nil {
		u.removeQuietly(newPath)
		return fmt.Errorf("failed to rename current binary: %w", err)
	}
	if err := u.renameFile(newPath, exe); err != nil {
		restoreErr := u.renameFile(prevPath, exe)
		u.removeQuietly(newPath)
		if restoreErr != nil {
			return fmt.Errorf("failed to rename new binary into place: %w (restoring the previous binary from %s also failed: %v)", err, prevPath, restoreErr)
		}
		return fmt.Errorf("failed to rename new binary into place: %w", err)
	}
	// Both renames succeeded: the update is applied. A failed directory fsync
	// is logged, not returned, so a completed swap is never reported as a
	// failure (which would skip the restart onto the new binary).
	if err := syncDir(filepath.Dir(exe)); err != nil {
		u.logf(slog.LevelWarn, "update applied but the binary directory could not be synced", "err", err)
	}
	return nil
}

// Rollback swaps the kept previous binary back and asks the Restarter for the
// restart: it runs ReaderCheck on <exe>.prev first and refuses with its
// reason; otherwise <exe> becomes <exe>.rolled-back (the name `make rollback`
// gives the binary it replaces) and <exe>.prev becomes <exe>. It is called only
// from the core.updater.rollback task body.
func (u *Updater) Rollback(rc *tasks.RC) error {
	ctx := rc.Context()
	refuse := func(err error) error {
		u.metrics.Rollback(ctx, "refused")
		return err
	}
	if u.d.Restarter == nil {
		return refuse(ErrNoRestarter)
	}
	end := rc.Phase("preconditions")
	exe, err := u.executablePath()
	if err != nil {
		end()
		return refuse(fmt.Errorf("executable path: %w", err))
	}
	prev := exe + ".prev"
	if fi, err := os.Stat(prev); err != nil || !fi.Mode().IsRegular() {
		end()
		return refuse(ErrNoPrevious)
	}
	if err := u.probeWritable(); err != nil {
		end()
		u.markNotWritable()
		return refuse(err)
	}
	if u.d.ReaderCheck == nil {
		end()
		return refuse(&Refusal{Reason: ReasonCannotDetermine, Detail: "the updater has no reader check, so it cannot tell whether the previous binary serves the store"})
	}
	if err := u.d.ReaderCheck(ctx, u.dbPath, prev); err != nil {
		end()
		return refuse(rollbackRefusal(err))
	}
	end()

	end = rc.Phase("swap")
	rolled := exe + ".rolled-back"
	if err := u.renameFile(exe, rolled); err != nil {
		end()
		return refuse(fmt.Errorf("failed to set the current binary aside: %w", err))
	}
	if err := u.renameFile(prev, exe); err != nil {
		restoreErr := u.renameFile(rolled, exe)
		end()
		if restoreErr != nil {
			return refuse(fmt.Errorf("failed to move the previous binary into place: %w (restoring the running binary from %s also failed: %v)", err, rolled, restoreErr))
		}
		return refuse(fmt.Errorf("failed to move the previous binary into place: %w", err))
	}
	if err := syncDir(filepath.Dir(exe)); err != nil {
		u.logf(slog.LevelWarn, "rollback done but the binary directory could not be synced", "err", err)
	}
	end()
	u.metrics.Rollback(ctx, "done")
	u.logf(slog.LevelInfo, "rolled back to the previous binary", "from", u.version)
	st := u.Status()
	st.PreviousKept = ""
	u.setStatus(st)

	end = rc.Phase("restart")
	defer end()
	if err := u.d.Restarter.Restart(context.WithoutCancel(ctx), restartReasonRollback); err != nil {
		return fmt.Errorf("the rollback was done but the restart failed (the process keeps running the old code until it is restarted): %w", err)
	}
	return nil
}

// rollbackRefusal adds to a ReaderCheck refusal what the operator does next: a
// previous binary older than a level the store reached cannot serve it, and
// only a restore goes back past that (05-backup).
func rollbackRefusal(err error) error {
	var r *Refusal
	if errors.As(err, &r) && (r.Reason == ReasonLevelNewer || r.Reason == ReasonFormatNewer) {
		return fmt.Errorf("%w; a binary swap cannot go back past a storage level step: use `make rollback-restore` (RELEASE=<tag> names the release to put back)", err)
	}
	return err
}

// FetchRelease downloads the one release named by version (never "latest", a
// URL or a path) into dest as apply's steps 2 and 3 do, and installs nothing:
// it touches neither <exe> nor <exe>.prev, opens no store and restarts
// nothing. It is the fetch behind `make rollback-restore RELEASE=<tag>`.
//
// The body goes to <dest>.part (mode 0755, fsynced, capped at the compiled-in
// DefaultMaxDownload: the command runs with the service stopped and reads no
// store, so no setting), is self-tested with --version-json (app == AppID,
// version == the tag) and only then renamed to dest. Any failure deletes the
// partial file and leaves dest absent.
func (u *Updater) FetchRelease(ctx context.Context, version, dest string) error {
	tag, ok := normalizeTag(version)
	if !ok || strings.EqualFold(strings.TrimSpace(version), "latest") {
		return ErrInvalidVersion
	}
	if strings.TrimSpace(dest) == "" {
		return errors.New("updater: fetch needs a destination path")
	}
	if exe, err := u.executablePath(); err == nil {
		if sameFile(dest, exe) || sameFile(dest, exe+".prev") {
			return errors.New("updater: the fetch destination is the running binary or its previous-binary slot; the fetch installs nothing")
		}
	}
	rel, err := u.releaseFor(ctx, tag)
	if err != nil {
		return fmt.Errorf("release %s: %w", tag, err)
	}
	asset, err := u.assetFor(rel)
	if err != nil {
		return err
	}
	part := dest + ".part"
	if _, err := u.download(ctx, asset, part, DefaultMaxDownload); err != nil {
		return err
	}
	if err := selfTest(ctx, part, u.opts.AppID, tag); err != nil {
		u.removeQuietly(part)
		return err
	}
	if err := os.Rename(part, dest); err != nil {
		u.removeQuietly(part)
		return fmt.Errorf("could not move the fetched binary into place: %w", err)
	}
	if err := syncDir(filepath.Dir(dest)); err != nil {
		u.logf(slog.LevelWarn, "fetched binary is in place but its directory could not be synced", "err", err)
	}
	return nil
}

// sameFile reports whether a and b name the same path once made absolute.
func sameFile(a, b string) bool {
	aa, errA := filepath.Abs(a)
	bb, errB := filepath.Abs(b)
	return errA == nil && errB == nil && aa == bb
}
