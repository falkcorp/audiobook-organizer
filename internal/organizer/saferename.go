// file: internal/organizer/saferename.go
// guid: 2df18e44-98f0-407e-ab5f-daf158f22554

package organizer

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"syscall"

	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// safeRename renames src to dst, refusing to overwrite an existing dst.
//
// POSIX rename(2) silently REPLACES an existing destination file, so a bare
// os.Rename on a path collision destroys another book's bytes. Every wired
// move/rename in this package must go through this helper (or perform its own
// explicit destination check, like MoveBookFile). Callers that intend to
// overwrite must delete dst explicitly first.
//
// The collision error is an *os.LinkError wrapping fs.ErrExist, so both
// os.IsExist(err) and errors.Is(err, fs.ErrExist) recognize it — matching the
// os.Link EEXIST behavior the organize worker pool already recovers from.
//
// There is an unavoidable TOCTOU window between the Lstat and the rename; the
// guard converts a silent overwrite into an explicit error in all but a
// sub-millisecond race, matching MoveBookFile's existing posture.
func safeRename(src, dst string) error {
	srcInfo, err := os.Lstat(src)
	if err != nil {
		return fmt.Errorf("stat rename source %s: %w", src, err)
	}

	if _, err := os.Lstat(dst); err == nil {
		slog.Warn("safeRename refusing to overwrite existing destination",
			"src", src, "dst", dst)
		return &os.LinkError{Op: "rename", Old: src, New: dst, Err: fs.ErrExist}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("stat rename destination %s: %w", dst, err)
	}

	if err := os.Rename(src, dst); err != nil {
		return err
	}

	return verifyRenamed(src, dst, srcInfo)
}

// verifyRenamed re-reads the filesystem after a rename that reported success.
//
// A rename returning nil is not evidence the file arrived: it says the syscall
// was accepted, which is a claim about the call, not about the tree. The
// separator bug is the case in point -- every one of those moves "succeeded",
// and the audio ended up in a directory nobody asked for, where it was
// invisible to the scanner and to every later lookup. 38,895 files across
// 1,145 books were misplaced by operations that all reported success.
//
// So the move is not complete until the destination has been read back:
//
//   - dst exists, and is the SAME KIND of thing the source was. Note that
//     safeRename moves directories as well as files -- ReOrganizeInPlace
//     renames whole book folders -- so this compares against the source
//     rather than demanding a regular file. An earlier version of this check
//     hard-coded "must be a regular file" and broke every directory move,
//     which the existing suite caught immediately.
//   - a regular file has the source's size. Catches a truncated or partially
//     written destination, which a bare rename cannot produce but a copy
//     fallback can. Directory sizes are filesystem bookkeeping, so they are
//     not compared.
//   - src is gone. If both paths exist the move silently became a copy, and
//     the next scan sees the book twice.
//
// This is cheap -- two Lstat calls against metadata the kernel just touched --
// and it converts a class of silent misplacement into a loud failure.
func verifyRenamed(src, dst string, srcInfo os.FileInfo) error {
	info, err := os.Lstat(dst)
	if err != nil {
		return fmt.Errorf("rename reported success but destination is unreadable %s: %w", dst, err)
	}
	if info.IsDir() != srcInfo.IsDir() {
		kind := func(fi os.FileInfo) string {
			if fi.IsDir() {
				return "a directory"
			}
			return "a file"
		}
		return fmt.Errorf("rename reported success but source was %s and destination %s is %s",
			kind(srcInfo), dst, kind(info))
	}
	if srcInfo.Mode().IsRegular() {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("rename reported success but destination %s is not a regular file (mode %s)", dst, info.Mode())
		}
		if info.Size() != srcInfo.Size() {
			return fmt.Errorf("rename reported success but destination %s is %d bytes, expected %d",
				dst, info.Size(), srcInfo.Size())
		}
	}
	if _, err := os.Lstat(src); err == nil {
		return fmt.Errorf("rename reported success but source %s still exists; the move became a copy", src)
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("rename reported success but source %s is in an unknown state: %w", src, err)
	}
	return nil
}

// finalizeExclusive publishes a fully written regular file tmp at dst WITHOUT
// ever replacing a dst that already exists. tmp is consumed on success.
//
// safeRename's Lstat-then-Rename has a TOCTOU window: two organize workers
// finishing the same dst at the same time both see "absent" and both rename,
// and rename(2) silently replaces — the loser's audio is gone with a success
// return. copyFile used to run exactly that race, and once its temp names
// became per-writer that window was the last way two workers could still
// destroy each other's output.
//
// os.Link is the primitive that closes it: link(2) is atomic and FAILS with
// EEXIST if dst appeared in the meantime, on every POSIX filesystem this
// project organizes onto (ext4, xfs, zfs, btrfs, apfs, and NFS/SMB when the
// server supports hard links). The link is then the published file and tmp is
// unlinked; both names are the same inode so there is no second copy.
//
// The collision error is an *os.LinkError wrapping fs.ErrExist so that
// os.IsExist and errors.Is(err, fs.ErrExist) both recognise it, the same shape
// safeRename and os.Link produce — callers' race recovery does not need to
// know which primitive refused.
//
// Filesystems that refuse hard links altogether (EPERM/ENOTSUP/EXDEV — exFAT,
// FAT32, some SMB mounts) fall back to safeRename and its documented
// sub-millisecond window. That is a narrowing, not a regression: those mounts
// had the window before this function existed.
//
// The temp is a scratch name of ours, so a failure to unlink it after the link
// landed is a leak for cleanupTempFiles to sweep, not a correctness problem.
// moveExclusive is the variant for a source that is a real file.
func finalizeExclusive(tmp, dst string) error {
	return linkMoveExclusive(tmp, dst, true)
}

// moveExclusive moves src to dst WITHOUT ever replacing a dst that already
// exists, for a src that is a real library file rather than a scratch temp.
//
// Regular files go through the same link-then-unlink as finalizeExclusive, so
// two movers racing for one dst cannot destroy each other: link(2) fails EEXIST
// for the loser. The one difference from finalizeExclusive is what an unlink
// failure means. A temp left behind is a leak; a SOURCE left behind is the
// same audio under two names, and the next scan sees the book twice. So here
// that is an error, and the caller must not record dst as the file's path.
//
// Directories cannot be hard-linked, so a directory move is renameDirExclusive,
// with rename(2)'s own directory semantics standing in for exclusivity: a
// rename onto an existing NON-EMPTY directory fails (ENOTEMPTY/EEXIST) and onto
// a file fails (ENOTDIR), so the only thing a directory rename can replace is
// an EMPTY directory — nothing is lost. An empty directory at dst is replaced
// on purpose; anything else at dst is refused before the syscall.
//
// A symlink source — what the `symlink` organization strategy leaves in the
// library — takes the same route. link(2) on a symlink is filesystem-defined
// (Linux links the symlink itself, Darwin follows it), so it cannot be the
// exclusive primitive; and it is the LINK that is this book's library entry,
// so renaming the link is the whole move. Until 2026-09-02 this fell through
// to linkMoveExclusive's regular-file check and every symlinked book became
// un-reorganizable with an error that talked about "finalize".
func moveExclusive(src, dst string) error {
	info, err := os.Lstat(src)
	if err != nil {
		return fmt.Errorf("stat move source %s: %w", src, err)
	}
	if info.IsDir() {
		return renameDirExclusive(src, dst, info)
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return safeRename(src, dst)
	}
	return linkMoveExclusive(src, dst, false)
}

// MoveExclusive is moveExclusive for callers outside the package -- the undo
// of an in-place move puts files back with the same no-overwrite guarantee
// the move itself had.
func MoveExclusive(src, dst string) error { return moveExclusive(src, dst) }

// beforeEmptyDirRename runs between renameDirExclusive's emptiness check and
// its rename(2). Tests set it to fill the destination in that window; it is
// nil in production.
var beforeEmptyDirRename func(dst string)

// renameDirExclusive moves directory src to dst. An absent dst goes through
// safeRename. An existing EMPTY directory at dst is replaced, which is what
// the organize caller already asks for (service.go skips its occupied-check
// for an empty destination directory) but could never get: safeRename's
// Lstat guard refuses every existing dst, so all 101 "destination already
// exists" failures of the 2026-09-23 scan auto-organize came from here, and
// 92 of those destinations were empty folders.
//
// Replacing is safe because rename(2) only replaces a directory that is
// empty at the moment of the syscall. If a file lands in dst after the
// dirIsEmpty check, the kernel fails with ENOTEMPTY (or EEXIST), which is
// returned as the same fs.ErrExist collision every other refusal here uses.
// Anything else at dst -- a non-empty directory, a file, a symlink, or a
// directory whose emptiness cannot be read -- is refused as before.
func renameDirExclusive(src, dst string, srcInfo os.FileInfo) error {
	dstInfo, err := os.Lstat(dst)
	if err != nil {
		// Absent, or unreadable: safeRename reports both exactly as before.
		return safeRename(src, dst)
	}
	if !dstInfo.IsDir() || !dirIsEmpty(dst) {
		collisionLog.Warn("exclusive move refusing to replace occupied destination src=%s dst=%s",
			logger.SanitizeLogValue(src), logger.SanitizeLogValue(dst))
		return &os.LinkError{Op: "rename", Old: src, New: dst, Err: fs.ErrExist}
	}
	if beforeEmptyDirRename != nil {
		beforeEmptyDirRename(dst)
	}
	// syscall.Rename, not os.Rename: os.Rename refuses any existing
	// destination directory with EEXIST before the kernel is asked, which is
	// exactly the replace-an-empty-directory case this function exists for.
	if err := syscall.Rename(src, dst); err != nil {
		if errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST) {
			return &os.LinkError{Op: "rename", Old: src, New: dst, Err: fs.ErrExist}
		}
		return &os.LinkError{Op: "rename", Old: src, New: dst, Err: err}
	}
	return verifyRenamed(src, dst, srcInfo)
}

// linkedDstLstat reads back the name linkMoveExclusive has just linked. It is
// a variable so a test can make that read fail; production never reassigns it.
var linkedDstLstat = os.Lstat

// linkMoveExclusive is the shared body of finalizeExclusive and moveExclusive:
// link src to dst (atomic, EEXIST if dst exists), verify dst, unlink src.
// The order matters: while src still exists a failed verification can be undone
// by removing dst, so an error leaves no file published that the caller does
// not know about. srcIsScratch decides whether a failed unlink of src is a
// leak (warn) or a duplicate library file (error).
func linkMoveExclusive(src, dst string, srcIsScratch bool) error {
	srcInfo, err := os.Lstat(src)
	if err != nil {
		return fmt.Errorf("stat finalize source %s: %w", src, err)
	}
	if !srcInfo.Mode().IsRegular() {
		return fmt.Errorf("exclusive move source %s is not a regular file (mode %s)", src, srcInfo.Mode())
	}

	if err := os.Link(src, dst); err != nil {
		if errors.Is(err, fs.ErrExist) {
			slog.Warn("exclusive move refusing to overwrite existing destination",
				"src", src, "dst", dst)
			return &os.LinkError{Op: "link", Old: src, New: dst, Err: fs.ErrExist}
		}
		if !linkUnsupported(err) {
			return fmt.Errorf("link %s to %s: %w", src, dst, err)
		}
		// This is a downgrade of the guarantee — the rename fallback has the
		// TOCTOU window the link does not — so it is logged where an operator
		// will see it, not at Debug.
		// EPERM here is usually Linux fs.protected_hardlinks refusing a link
		// to a file this process does not own (a torrent client's output),
		// not a filesystem without hard links — the log names the errno and
		// leaves the diagnosis to the reader rather than guessing wrong.
		slog.Warn("exclusive move: link refused, falling back to rename with its race window",
			"src", src, "dst", dst, "error", err)
		return safeRename(src, dst)
	}

	// dst is published; src is a second name for the same inode.
	if err := verifyLinked(dst, srcInfo); err != nil {
		return takeBackLink(src, dst, err)
	}

	if err := os.Remove(src); err != nil && !errors.Is(err, fs.ErrNotExist) {
		if !srcIsScratch {
			// The move failed, and the caller will treat it as not having
			// happened (a multi-file move does not count it as moved, so its
			// rollback would never touch dst). Take the new name back so the
			// failure leaves nothing behind: src still names the file.
			if unErr := os.Remove(dst); unErr != nil && !errors.Is(unErr, fs.ErrNotExist) {
				return fmt.Errorf("moved %s to %s but the source name could not be removed (%v), and removing the new name also failed, so both now name the same file: %w", src, dst, err, unErr)
			}
			return fmt.Errorf("could not move %s to %s: the source name could not be removed, so the new name was taken back: %w", src, dst, err)
		}
		slog.Warn("finalizeExclusive: published destination but could not remove temp name",
			"tmp", src, "dst", dst, "error", err)
	}
	return nil
}

// verifyLinked reads dst back and checks it is the file srcInfo describes.
func verifyLinked(dst string, srcInfo os.FileInfo) error {
	info, err := linkedDstLstat(dst)
	if err != nil {
		return fmt.Errorf("link reported success but destination is unreadable %s: %w", dst, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("link reported success but destination %s is not a regular file (mode %s)", dst, info.Mode())
	}
	if info.Size() != srcInfo.Size() {
		return fmt.Errorf("link reported success but destination %s is %d bytes, expected %d",
			dst, info.Size(), srcInfo.Size())
	}
	if !os.SameFile(info, srcInfo) {
		return fmt.Errorf("link reported success but destination %s is not the file that was linked", dst)
	}
	return nil
}

// takeBackLink removes a dst that failed verification and returns cause. It
// removes dst only when src and dst both read back as one file, so the bytes
// stay at src; anything else is left where it is and named in the error.
func takeBackLink(src, dst string, cause error) error {
	srcInfo, srcErr := os.Lstat(src)
	dstInfo, dstErr := os.Lstat(dst)
	switch {
	case errors.Is(dstErr, fs.ErrNotExist):
		return cause
	case srcErr != nil || dstErr != nil || !os.SameFile(srcInfo, dstInfo):
		logger.ErrorCtx(context.Background(), "exclusive move: unverified destination left in place; it is not proven to be the source file",
			"src", src, "dst", dst, "error", logger.SanitizeLogErr(cause))
		return fmt.Errorf("%w; %s was left in place because it is not proven to be the same file as %s", cause, dst, src)
	}
	if err := os.Remove(dst); err != nil && !errors.Is(err, fs.ErrNotExist) {
		logger.ErrorCtx(context.Background(), "exclusive move: unverified destination could not be removed",
			"src", src, "dst", dst, "error", logger.SanitizeLogErr(err))
		return fmt.Errorf("%w; removing %s also failed (%v), so it and %s name the same file", cause, dst, err, src)
	}
	return cause
}

// linkUnsupported reports whether a link(2) failure means "this filesystem
// does not do hard links" rather than "this particular link was refused".
// Only the former justifies falling back to a rename; anything else (EACCES on
// the directory, ENOSPC for the dirent, EIO) must surface as the error it is.
//
// ENOSYS is FUSE and some network filesystems that do not implement link at
// all. EOPNOTSUPP is compared outside the switch because on Linux it is the
// same value as ENOTSUP (a duplicate case would not compile) while on Darwin
// they are distinct errnos (45 vs 102) and both are seen in the wild.
func linkUnsupported(err error) bool {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return false
	}
	if errno == syscall.EOPNOTSUPP {
		return true
	}
	switch errno {
	case syscall.EPERM, syscall.ENOTSUP, syscall.EXDEV, syscall.EMLINK, syscall.ENOSYS:
		return true
	}
	return false
}
