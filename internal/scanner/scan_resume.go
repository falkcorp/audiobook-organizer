// file: internal/scanner/scan_resume.go
// version: 1.0.0
// guid: 3f6a8c20-9d14-4b7e-a2c5-1e84d07b5f39
// last-edited: 2026-12-03

package scanner

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"

	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// ScanCheckpoint is the position a scan persists so a restart can continue
// instead of starting over.
type ScanCheckpoint struct {
	// FolderIdx is the index, into the scan's folder list, of the folder to
	// resume in: every folder before it is finished.
	FolderIdx int
	// ItemOffset is how many books of that folder are already done.
	ItemOffset int
	// FoldersFingerprint identifies the folder list FolderIdx was counted
	// against. Persist it with the index and hand it back as
	// ScanRequest.ResumeFoldersFingerprint.
	FoldersFingerprint string
}

// folderPrefixFingerprints returns, for every k, a digest of folders[:k+1]. It
// is a hash chain (each digest folds the previous one in), so the whole table
// costs one pass however many checkpoints are taken: a scan checkpoints once
// per folder, and re-hashing the prefix each time would be quadratic over a
// list of thousands.
//
// Each path is length-prefixed, so ["ab","c"] and ["a","bc"] differ.
func folderPrefixFingerprints(folders []string) []string {
	out := make([]string, len(folders))
	var prev [sha256.Size]byte
	var lenBuf [binary.MaxVarintLen64]byte
	for i, f := range folders {
		h := sha256.New()
		h.Write(prev[:])
		h.Write(lenBuf[:binary.PutUvarint(lenBuf[:], uint64(len(f)))])
		h.Write([]byte(f))
		h.Sum(prev[:0])
		out[i] = hex.EncodeToString(prev[:])
	}
	return out
}

// fingerprintAt is the fingerprint to store for resume index idx: the digest of
// the folders the index depends on, the finished ones and the one in flight.
// idx == len(folders) (the last folder just finished) covers the whole list.
//
// It deliberately does NOT cover the folders after idx. The tail of the list is
// dirty-book folders, and a run that is interrupted clears needs_rescan on the
// ones it finished, so the tail is expected to shrink before the restart; a
// whole-list digest would discard nearly every real checkpoint.
func fingerprintAt(prefix []string, idx int) string {
	if len(prefix) == 0 {
		return ""
	}
	return prefix[min(idx, len(prefix)-1)]
}

// resolveResume checks the resume position in req against the folder list this
// run built. When it still describes the same folders it returns req
// unchanged; when it does not it returns a copy with the position cleared, so
// the scan starts from the first folder and the incremental scan cache skips
// whatever is unchanged.
//
// An index into a list says nothing once the list changes. The list this run
// builds is not the list the checkpointed run built: the dirty-folder scope
// shortened it from thousands of entries to a handful, and an old index applied
// to the new list skips every folder in it while the scan reports success.
// A checkpoint written before the fingerprint existed has none and cannot be
// verified, so it is discarded too; that costs one incremental pass, once.
func resolveResume(req *ScanRequest, folders []string, log logger.Logger) *ScanRequest {
	if req.ResumeFolderIdx == 0 && req.ResumeItemOffset == 0 {
		return req
	}
	reason := ""
	switch {
	case req.ResumeFoldersFingerprint == "":
		reason = "it has no folder-list fingerprint (written before fingerprints existed)"
	case req.ResumeFolderIdx < 0 || req.ResumeFolderIdx > len(folders):
		reason = "its folder index is outside this run's folder list"
	case fingerprintAt(folderPrefixFingerprints(folders), req.ResumeFolderIdx) != req.ResumeFoldersFingerprint:
		reason = "the folders up to its position are not the ones this run is scanning"
	}
	if reason == "" {
		return req
	}
	log.Info("Discarding scan checkpoint (folder %d, offset %d of %d folders) and starting from the first folder: %s",
		req.ResumeFolderIdx, req.ResumeItemOffset, len(folders), reason)
	cleared := *req
	cleared.ResumeFolderIdx, cleared.ResumeItemOffset, cleared.ResumeFoldersFingerprint = 0, 0, ""
	return &cleared
}

// folderCheckpointer adapts the caller's checkpoint callback to the
// (folderIdx, itemOffset) shape the folder loop reports, adding the
// fingerprint of the folder list. It returns nil when there is no callback.
func folderCheckpointer(cb func(ScanCheckpoint), folders []string) func(folderIdx, itemOffset int) {
	if cb == nil {
		return nil
	}
	prefix := folderPrefixFingerprints(folders)
	return func(folderIdx, itemOffset int) {
		cb(ScanCheckpoint{
			FolderIdx:          folderIdx,
			ItemOffset:         itemOffset,
			FoldersFingerprint: fingerprintAt(prefix, folderIdx),
		})
	}
}
