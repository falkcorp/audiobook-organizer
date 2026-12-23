// file: internal/scanner/folder_book.go
// guid: db69758a-cdfe-41ca-9d2b-d8eb9895b392

package scanner

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"slices"

	"github.com/falkcorp/audiobook-organizer/internal/bookfileaudio"
	"github.com/falkcorp/audiobook-organizer/internal/fileops"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"golang.org/x/sync/errgroup"
)

// MaxFolderBookFiles is the most audio files one folder may give a single book.
// It is the scan's own ceiling (maxDirectoryBookFiles), exported so a caller
// that imports a named folder as one book can refuse an oversized folder up
// front, with an answer, instead of handing it to CreateFolderBookFiles, which
// refuses by logging and creating nothing.
const MaxFolderBookFiles = maxDirectoryBookFiles

// CreateFolderBookFiles creates the book_file rows of ONE book whose row
// already exists with FilePath == folderPath, one row per entry of files, using
// the same creation path as a scanned multi-file book
// (createBookFilesForBookWithAudio): the file list is taken as given, each row
// reads its file's tags and content hash, and the track/disc numbers the tags
// state replace the list-order positions only when metadata.JudgeTagPositions
// trusts them for the book as a whole.
//
// files must be every audio file of the book, in the order a book falls back to
// when its tag numbers are refused (natural filename order). It is passed
// explicitly: with an empty list the scan path re-reads the folder, which would
// attach files the caller did not choose.
//
// hashes (filePath -> content hash, ComputeFileHash) is optional; a file with
// an entry is not hashed again. A caller with many files computes them
// concurrently and hands the map over, because the row loop here is sequential.
//
// It returns nothing, and that is not an oversight to paper over: the scan path
// reports a missing store, a failed lookup, the MaxFolderBookFiles ceiling, a
// retired claim and a failed batch write only in the log, and the rows it did
// write are not distinguishable from the result. A caller MUST read the book's
// rows back (GetBookFiles) and compare them with files before it reports
// success. It uses the store set by SetStore, not one the caller holds.
func CreateFolderBookFiles(folderPath string, files []string, hashes map[string]string, scanLog logger.Logger) {
	// keepFilePath: the book's FilePath is the folder already, so there is
	// nothing to normalize, and a refusal must never move the row.
	createBookFilesForBookWithAudio(folderPath, files, scanLog, keepFilePath, hashes, nil, MaxFolderBookFiles, nil)
}

// FolderHoldReason says why a folder is not ready to be imported as a book.
type FolderHoldReason string

const (
	// FolderHoldPartialDownload: the folder, or a file in it, belongs to a
	// torrent that is still below 100%.
	FolderHoldPartialDownload FolderHoldReason = "partial_download"
	// FolderHoldRecentlyWritten: the download client could not be asked what is
	// still downloading, and a file was written within the quiet window.
	FolderHoldRecentlyWritten FolderHoldReason = "recently_written"
	// FolderHoldMissingAudio: a file has a blank stretch where its audio never
	// arrived (fileops.CheckNoGap).
	FolderHoldMissingAudio FolderHoldReason = "missing_audio"
)

// FolderHold is the verdict HoldFolderBook returns for a folder that must wait.
type FolderHold struct {
	Reason FolderHoldReason
	// Paths names up to a handful of the held paths (the folder itself, or the
	// files), already safe to log and to return to a caller.
	Paths []string
	// Count is how many paths were held, which can exceed len(Paths).
	Count int
}

// HoldFolderBook asks the scan's own partial-download gate (partial_downloads.go)
// whether a folder about to be imported as ONE book is still being written, and
// returns nil when it is not. It is the same decision a scan makes, through the
// same source (SetUnfinishedDownloadsSource), the same guard roots and the same
// fail-open rules, so a folder import cannot read what a scan would leave alone:
//
//   - the folder, or any of files, lies under the content path of a torrent
//     still below 100% (FolderHoldPartialDownload);
//   - the download client could not be asked and a file was written within
//     degradedQuietWindow (FolderHoldRecentlyWritten);
//   - a file has part of its audio missing (FolderHoldMissingAudio), which needs
//     no download client to tell.
//
// A scan skips the held files and imports the rest. A folder import must not:
// one book is made of every file or of none, and a book short of the files
// still downloading is exactly the defect the gate exists to prevent. The
// caller refuses the whole import. folder and files must be resolved paths.
//
// With no source installed, or nothing downloading, only the last one can hold.
func HoldFolderBook(ctx context.Context, folder string, files []string, log logger.Logger) *FolderHold {
	ctx, deferrals, own := withScanDeferrals(ctx)
	deferrals.ensureFetched(ctx, log, func() []string { return unfinishedGuardRoots(log) })
	if own {
		defer deferrals.reportSummary(log)
	}

	hold := &FolderHold{}
	add := func(path string) {
		hold.Count++
		if len(hold.Paths) < deferralSampleSize {
			hold.Paths = append(hold.Paths, logger.SanitizeLogValue(path))
		}
	}

	if set := deferrals.unfinished(); set != nil {
		if set.covers(folder) {
			deferrals.notePartial(folder, true)
			hold.Reason = FolderHoldPartialDownload
			add(folder)
			return hold
		}
		for _, f := range files {
			if set.covers(f) {
				deferrals.notePartial(f, false)
				hold.Reason = FolderHoldPartialDownload
				add(f)
			}
		}
		if hold.Count > 0 {
			return hold
		}
	}

	for _, f := range files {
		info, err := os.Lstat(f)
		if err != nil {
			continue
		}
		if deferrals.holdRecent(fs.FileInfoToDirEntry(info)) {
			deferrals.noteRecent(f)
			hold.Reason = FolderHoldRecentlyWritten
			add(f)
		}
	}
	if hold.Count > 0 {
		return hold
	}

	for _, f := range files {
		if err := fileops.CheckNoGap(f); errors.Is(err, fileops.ErrAudioGap) {
			log.Info("folder import: %s", logger.SanitizeLogValue(err.Error()))
			hold.Reason = FolderHoldMissingAudio
			add(f)
		}
	}
	if hold.Count > 0 {
		return hold
	}
	return nil
}

// folderReadWorkers bounds how many files ReadFolderFiles reads at once. The
// work is a tag read and a hash of up to 100 MB per file off a disk or NAS, so
// it is I/O-bound: a small fixed number, not NumCPU.
const folderReadWorkers = 4

// ReadFolderFiles reads every file of a folder once, with at most
// folderReadWorkers reads at a time, and returns what the book rows need and
// what the scan's unreadable-file gate needs from the same read:
//
//   - hashes maps a file to its content hash (ComputeFileHash's algorithm); a
//     file that could not be hashed is absent, and the row writer hashes it
//     itself;
//   - unreadable lists, in the order of files, each file whose tags could not be
//     read and whose audio could not be read either. That is the rule a scan
//     applies to a NEW file (newFileAudioUnreadable): a read that stalled counts
//     as unreadable, a probe that could not run (no ffprobe, a dead mount) does
//     not. Every file of a folder import is new, because the duplicate check
//     refuses the folder otherwise.
//
// Reads are bounded (ProcessFileWithTimeout) and honour ctx; a cancelled ctx is
// returned as the error.
func ReadFolderFiles(ctx context.Context, files []string, log logger.Logger) (hashes map[string]string, unreadable []string, err error) {
	sums := make([]string, len(files))
	bad := make([]bool, len(files))
	// Bounded: g.Go blocks while folderReadWorkers reads are in flight. The
	// workers never return an error (a file that cannot be read is a verdict,
	// recorded in bad), so this is a plain Group, not WithContext.
	var g errgroup.Group
	g.SetLimit(folderReadWorkers)
	for i, f := range files {
		// A cancelled request starts no further read. Checked here for the
		// files not yet started and again inside the worker for the one that
		// was waiting on a slot while the cancel arrived: a file started after
		// the cancel would run ProcessFile on a request nobody waits for.
		if ctx.Err() != nil {
			break
		}
		g.Go(func() error {
			if ctx.Err() != nil {
				return nil
			}
			_, mi, hash, pfErr := ProcessFileWithTimeout(ctx, f)
			sums[i] = hash
			if mi != nil {
				return nil
			}
			if processFileStalled(ctx, pfErr) {
				bad[i] = ctx.Err() == nil
				return nil
			}
			unreadableAudio, why := bookfileaudio.AudioUnreadable(f)
			if unreadableAudio {
				log.Debug("folder import: tags and audio of %s are both unreadable (%s)",
					logger.SanitizeLogValue(f), logger.SanitizeLogValue(why))
				bad[i] = true
			}
			return nil
		})
	}
	// The workers record a verdict per file and return nil; Wait can only
	// carry a future worker's error, which ends the read like ctx does.
	if err := g.Wait(); err != nil {
		return nil, nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	hashes = make(map[string]string, len(files))
	for i, f := range files {
		if sums[i] != "" {
			hashes[f] = sums[i]
		}
		if bad[i] {
			unreadable = append(unreadable, f)
		}
	}
	return hashes, unreadable, nil
}

// GroupFolderFiles runs the scan's grouping (groupFilesIntoBooks) over the
// audio files directly in one folder and reports what it made of them.
//
// books is how many books the scan would make. When it is exactly one, ordered
// is that book's files in the scan's own order (tag track numbers or the
// chapter-position reading of the names, "Part 2, Chapter 01" after "Part 1,
// Chapter 12"); otherwise ordered is files unchanged, in the order given. The
// caller keeps its natural-filename order for a folder the scan would split,
// because a folder import is the explicit statement that the folder is one book.
func GroupFolderFiles(ctx context.Context, files []string) (ordered []string, books int) {
	grouped := groupFilesIntoBooks(ctx, files)
	if len(grouped) != 1 {
		return files, len(grouped)
	}
	segs := grouped[0].SegmentFiles
	if len(segs) != len(files) || !sameFileSet(segs, files) {
		return files, 1
	}
	return slices.Clone(segs), 1
}

// sameFileSet reports whether a and b hold the same paths, in any order.
func sameFileSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	have := make(map[string]int, len(a))
	for _, p := range a {
		have[p]++
	}
	for _, p := range b {
		if have[p] != 1 {
			return false
		}
	}
	return true
}
