// file: internal/scanner/scan_resume.go
// version: 2.0.0
// guid: 3f6a8c20-9d14-4b7e-a2c5-1e84d07b5f39
// last-edited: 2026-12-07

package scanner

import (
	"slices"

	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// ScanCheckpoint is the position a scan persists so a restart can continue
// instead of starting over.
//
// It is a cursor over the scan's folder list in sorted order, keyed by folder
// PATH, not by list index: every folder that sorts strictly before FolderPath
// is finished, and in FolderPath itself the first ItemOffset books are done.
//
// Why a path and not an index (2026-12-07). Until v2.0.0 the checkpoint was an
// index into the list plus a hash chain over folders[0..idx], and a run whose
// list differed anywhere before the index discarded the checkpoint. On the
// production library the list differs on EVERY run: auto-organize moves books
// between folders, dirty folders are cleared and added, and the count went
// 40,078 -> 39,217 -> 39,144 between three restarts on 2026-12-06. Prod's journal
// shows the guard firing at folder 7, 29,676 and 11,133, so a ~10 h scan that
// is restarted more often than every 10 h never finished. A path cursor needs no
// such guard: it cannot point at a different folder, because it names the
// folder.
type ScanCheckpoint struct {
	// FolderPath is the folder to resume in. Every folder sorting before it
	// is done. A finished folder is recorded as doneCursor(path), which sorts
	// after that path and before every other path.
	FolderPath string
	// ItemOffset is how many books of FolderPath are already done. It applies
	// only to a folder whose path is exactly FolderPath.
	ItemOffset int
}

// doneCursor is the cursor for "this folder and everything before it is
// finished". NUL cannot occur in a path, so path+"\x00" sorts after path and
// before every other path that follows it.
func doneCursor(path string) string { return path + "\x00" }

// orderFoldersForResume sorts the folder list and drops exact duplicates, so a
// path cursor means the same thing in every run. The order the list was built
// in carries no meaning the scan depends on: each entry is walked on its own.
func orderFoldersForResume(folders []string) []string {
	out := slices.Clone(folders)
	slices.Sort(out)
	return slices.Compact(out)
}

// resolveResume returns req with a usable resume position. A request without
// a folder path has no position: an offset alone (a checkpoint written before
// path cursors existed, which carried a list index instead) cannot be placed,
// so it is cleared and the scan starts from the first folder, with the
// incremental cache skipping what is unchanged. That costs one pass, once.
func resolveResume(req *ScanRequest, log logger.Logger) *ScanRequest {
	if req.ResumeFolderPath != "" || req.ResumeItemOffset == 0 {
		return req
	}
	log.Info("Discarding scan checkpoint (offset %d) and starting from the first folder: it names no folder (written before path cursors existed)",
		req.ResumeItemOffset)
	cleared := *req
	cleared.ResumeItemOffset = 0
	return &cleared
}

// resumeSkips reports whether folder is finished according to req's cursor.
func resumeSkips(req *ScanRequest, folder string) bool {
	return req.ResumeFolderPath != "" && folder < req.ResumeFolderPath
}

// resumeOffset is the number of books of folder already done.
func resumeOffset(req *ScanRequest, folder string) int {
	if req.ResumeFolderPath != "" && folder == req.ResumeFolderPath {
		return req.ResumeItemOffset
	}
	return 0
}

// folderCheckpointer adapts the caller's checkpoint callback to the
// (folderIdx, itemOffset) shape the chunk loop reports, naming the folder by
// path. It returns nil when there is no callback.
func folderCheckpointer(cb func(ScanCheckpoint), folders []string) func(folderIdx, itemOffset int) {
	if cb == nil {
		return nil
	}
	return func(folderIdx, itemOffset int) {
		cb(ScanCheckpoint{FolderPath: folders[folderIdx], ItemOffset: itemOffset})
	}
}

// folderDoneCheckpointer returns a callback that records folders[folderIdx]
// (and so every folder before it) as finished. It returns nil when there is no
// callback.
func folderDoneCheckpointer(cb func(ScanCheckpoint), folders []string) func(folderIdx int) {
	if cb == nil {
		return nil
	}
	return func(folderIdx int) {
		cb(ScanCheckpoint{FolderPath: doneCursor(folders[folderIdx])})
	}
}
