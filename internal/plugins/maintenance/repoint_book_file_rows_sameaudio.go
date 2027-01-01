// file: internal/plugins/maintenance/repoint_book_file_rows_sameaudio.go
// guid: f3ba5556-2ffd-4a61-ad59-e130e6f0e9ee

package maintenance

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/fileops"
)

// The same_audio_copy item of repoint-book-file-rows; see SAME AUDIO in
// repoint_book_file_rows.go.
//
// Some books record only their file under books/itunes while a library file with
// the same audio sits on disk without a record: about 20 of the visible ones on
// 2026-12-29. Pointing the row at that file keeps the book's id, details and
// listening progress, which restoring a trashed twin would not.

// How same_audio_copy was proven (rbfResult.SameAudio).
const (
	rbfSameBytes     = "same_bytes"
	rbfSameAudioOnly = "same_audio_other_tags"
)

// rbfSameAudioGate returns why the row may not use same_audio_copy at all.
// statErr is the error of the stat that gave old.
func rbfSameAudioGate(env rbfEnv, rp rbfRepoint, row *database.BookFile, old fs.FileInfo, statErr error, r *rbfResult) string {
	r.Gates.OldPathMissing = rbfGateFail
	switch {
	case rp.ReplaceWrongFile || rp.AllowHashMismatch || rp.NewFileHash != "" || rp.OldFileHash != "":
		return "same_audio_copy does not combine with replace_wrong_file, allow_hash_mismatch or the file hashes"
	case errors.Is(statErr, fs.ErrNotExist):
		r.Gates.OldPathMissing = rbfGatePass
		return "same_audio_copy needs the row's file on disk to compare with; it is missing: " + row.FilePath
	case statErr != nil:
		return "same_audio_copy cannot read the row's file: " + statErr.Error()
	case !old.Mode().IsRegular():
		return "the row's path is present and is not a regular file: " + row.FilePath
	case !rbfIsITunes(env, row.FilePath):
		return "same_audio_copy is only for a row under the iTunes tree: " + row.FilePath
	}
	return ""
}

// rbfProveSameAudio proves that newPath is a file of its own holding the audio
// of oldPath: every byte the same, or, when only the tags differ, every byte of
// the audio. filehash.BookFileHash does not do here, because it samples a file
// over 100 MB.
func rbfProveSameAudio(env rbfEnv, oldPath string, old fs.FileInfo, newPath string, info fs.FileInfo, r *rbfResult) string {
	r.Gates.HashMatch = rbfGateFail
	// A link back into the tree is not a copy: it goes when the tree does.
	resolved, err := filepath.EvalSymlinks(newPath)
	if err != nil {
		return "resolve new_path: " + err.Error()
	}
	if os.SameFile(old, info) || rbfIsITunes(env, resolved) {
		return "new_path is the iTunes file itself under another name, not a copy of it: " + newPath
	}
	proof := rbfSameBytes
	same, err := rbfEqualBytes(oldPath, newPath, old.Size(), info.Size())
	if err != nil {
		return "compare the two files: " + err.Error()
	}
	if !same {
		if err := fileops.SameAudio(oldPath, newPath); err != nil {
			return "new_path is not proven to hold the same audio: " + err.Error()
		}
		proof = rbfSameAudioOnly
		r.addWarning("the two files hold the same audio but differ in their tags or layout")
	}
	hash, err := rbfHash(newPath)
	if err != nil {
		return "hash new_path: " + err.Error()
	}
	r.DiskHash, r.SameAudio = hash, proof
	r.Gates.HashMatch = rbfGatePass
	return ""
}

// rbfEqualBytes reports whether the files a and b hold the same bytes.
func rbfEqualBytes(a, b string, sizeA, sizeB int64) (bool, error) {
	if sizeA != sizeB {
		return false, nil
	}
	fa, err := os.Open(a)
	if err != nil {
		return false, err
	}
	defer fa.Close()
	fb, err := os.Open(b)
	if err != nil {
		return false, err
	}
	defer fb.Close()
	const chunk = 1 << 20
	ba, bb := make([]byte, chunk), make([]byte, chunk)
	for {
		na, errA := io.ReadFull(fa, ba)
		nb, errB := io.ReadFull(fb, bb)
		if !bytes.Equal(ba[:na], bb[:nb]) {
			return false, nil
		}
		doneA := errors.Is(errA, io.EOF) || errors.Is(errA, io.ErrUnexpectedEOF)
		doneB := errors.Is(errB, io.EOF) || errors.Is(errB, io.ErrUnexpectedEOF)
		switch {
		case errA != nil && !doneA:
			return false, fmt.Errorf("read %s: %w", a, errA)
		case errB != nil && !doneB:
			return false, fmt.Errorf("read %s: %w", b, errB)
		case doneA || doneB:
			return doneA == doneB, nil
		}
	}
}
