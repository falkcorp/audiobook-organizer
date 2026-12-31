// file: internal/plugins/maintenance/file_hash_fixer.go
// guid: 5c1e8a37-92d4-4f6b-b0e3-7a8d15c4f926

package maintenance

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/falkcorp/audiobook-organizer/internal/taskkit"

	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/filehash"
	"github.com/falkcorp/audiobook-organizer/internal/fileops"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

// fileHashFixerID is the Repairs-lane id of the wrong-checksum fixer.
const fileHashFixerID = "maintenance.wrong-file-hashes"

const (
	// fhHeadBytes is how much of a file the old iTunes importer hashed.
	fhHeadBytes = 1 << 20

	// fhWorkers is small on purpose: every item reads a file.
	fhWorkers = 4

	// fhTagBytes is the most a changed tag at a file's end was seen to add (2,009
	// in the live library, where the smallest other recording differed by 7,812).
	fhTagBytes = 4096

	fhClassHead  = "first_megabyte"
	fhClassWhole = "whole_file"
	fhClassSize  = "size_only"

	fhSkipRight   = "already_right"
	fhSkipGone    = "gone"
	fhSkipNoFile  = "file_not_found"
	fhSkipSize    = "size_differs"
	fhSkipChanged = "content_differs"
	fhSkipAudio   = "maybe_wrong_audio"
	fhSkipError   = "error"
)

// fileHashFixer corrects file_hash values that an old writer made with another
// algorithm (issue 3050).
//
// WHY THEY EXIST. file_hash must hold filehash.BookFileHash. Until 2026-09-01 the
// iTunes importer stored the SHA-256 of a file's first megabyte, and two other
// writers stored the whole-file SHA-256, which differs above filehash.Threshold.
// All are 64 hex characters, so only reading the file tells them apart. A wrong
// value hides the file's exact duplicates, and two files that share a first
// megabyte look identical.
//
// WRONG SIZES. The same import also gave some rows the size of another copy of
// the audio. The size on disk replaces it, together with the hash or, when the
// hash is right, alone: a right hash proves the bytes, so only the size is wrong.
//
// WRONG AUDIO. A size that is far off, or a sibling with the same audio, means the
// record may point at a file with another part's audio. The recorded size is then
// the best clue to the right file, so the row is held and nothing is overwritten.
//
// WHAT IS PROVEN. A row is offered only when its stored hash IS the old digest of
// the bytes on disk now. When the size differs too, a first-megabyte match says
// nothing about the rest of the file, so that row is offered for review. A hash that matches no
// known algorithm means the content changed, and correcting that here would hide
// the change from the scanner, which compares hashes to notice a replaced file
// and drop what was measured from the old one. Those rows are listed, not offered.
//
// WHICH ROWS. By default those with no original_file_hash: the old importer left
// it empty and the scanner sets it. {"all": true} checks every row, which reads
// the whole library; {"book_ids": [...]} checks those books' rows.
//
// CONCURRENCY. One item per file row on a small pool; the plan only reads.
type fileHashFixer struct{ p *Plugin }

func newFileHashFixer(p *Plugin) *fileHashFixer { return &fileHashFixer{p: p} }

var _ repairs.Fixer = (*fileHashFixer)(nil)

type fileHashParams struct {
	All     bool     `json:"all"`
	BookIDs []string `json:"book_ids"`
}

func (f *fileHashFixer) ID() string    { return fileHashFixerID }
func (f *fileHashFixer) Title() string { return "Fix wrong file checksums" }
func (f *fileHashFixer) Description() string {
	return "An old import saved the checksum of only the first megabyte of a file, so exact copies of it were not " +
		"found. This reads the suspect files and lists those whose saved checksum is wrong in that known way. Apply " +
		"saves the right checksum and file size. Files whose content changed since are listed but left alone. It changes no files. " +
		"Run the trial first."
}

// Meta implements repairs.Fixer.
func (f *fileHashFixer) Meta() repairs.Meta {
	return repairs.Meta{Group: repairs.GroupFiles, Rank: 5,
		Summary: "Corrects checksums and file sizes an old import saved wrong."}
}

// Writes implements repairs.Fixer: SetFileHash writes the row and its undo rows.
func (f *fileHashFixer) Writes() []bookres.Resource {
	return []bookres.Resource{bookres.BookFiles, bookres.Operations}
}

// ITunesDatabaseOnly: only the file record is written, never the file.
func (f *fileHashFixer) ITunesDatabaseOnly() bool { return true }

func (f *fileHashFixer) store(ctx context.Context) (OpsStore, error) {
	st := f.p.fixerStores(ctx)
	if st == nil || st.OpsStore() == nil {
		return nil, errors.New("database not initialized")
	}
	return st.OpsStore(), nil
}

// Plan implements repairs.Fixer. It writes nothing.
func (f *fileHashFixer) Plan(ctx context.Context, raw json.RawMessage, rep repairs.Reporter) ([]repairs.Row, error) {
	var params fileHashParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return nil, fmt.Errorf("%s params: %w", fileHashFixerID, err)
		}
	}
	store, err := f.store(ctx)
	if err != nil {
		return nil, err
	}
	cores, err := store.GetAllBookFilesCore()
	if err != nil {
		return nil, fmt.Errorf("list book files: %w", err)
	}
	books := make(map[string]bool, len(params.BookIDs))
	for _, id := range params.BookIDs {
		books[id] = true
	}
	cands := slices.DeleteFunc(slices.Clone(cores), func(c database.BookFileCore) bool {
		if c.Retired || c.Missing || c.FileHash == "" {
			return true
		}
		if len(books) > 0 {
			return !books[c.BookID]
		}
		return !params.All && c.OriginalFileHash != ""
	})
	slices.SortFunc(cands, func(a, b database.BookFileCore) int {
		return cmp.Or(cmp.Compare(a.BookID, b.BookID), cmp.Compare(a.FilePath, b.FilePath))
	})
	rows := make([]repairs.Row, len(cands))
	var done atomic.Int64
	// Each worker writes only rows[i].
	runErr := taskkit.RunItems(ctx, rep, indexesOf(len(cands)), func(ctx context.Context, i int) error {
		defer done.Add(1)
		row, err := fhRow(ctx, store, cands[i].BookID, cands[i].ID)
		if err != nil {
			row.Skipped, row.SkipReason, row.Reason, row.Risk = fhSkipError, err.Error(), err.Error(), repairs.RiskReview
			row.Fingerprint = fhFingerprint(row)
		}
		rows[i] = row
		return nil
	}, taskkit.ItemsOptions{
		Concurrency: fhWorkers,
		ErrMode:     taskkit.ErrModeCollect,
		// Label runs inside the workers: it reads only the atomic.
		Label: func(_, total int) string { return fmt.Sprintf("Checking file checksums %d/%d", done.Load(), total) },
	})
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if runErr != nil {
		return nil, runErr
	}
	return slices.DeleteFunc(rows, func(r repairs.Row) bool { return r.Skipped == fhSkipRight || r.Skipped == fhSkipGone }), nil
}

// Replan implements repairs.Fixer: the file is read again.
func (f *fileHashFixer) Replan(ctx context.Context, _ json.RawMessage, planned repairs.Row, _ repairs.Reporter) (repairs.Row, error) {
	store, err := f.store(ctx)
	if err != nil {
		return repairs.Row{}, err
	}
	if len(planned.BookIDs) != 1 {
		return repairs.Row{}, fmt.Errorf("%s: row %s names no book", fileHashFixerID, planned.RowID)
	}
	return fhRow(ctx, store, planned.BookIDs[0], planned.RowID)
}

// fhDecision is what Apply writes: the row as it was read, and its right hash and size.
type fhDecision struct {
	file database.BookFile
	hash string
	size int64
}

// fhRow decides one file row by reading its file. Its row id is the file's.
func fhRow(ctx context.Context, store OpsStore, bookID, fileID string) (repairs.Row, error) {
	r := repairs.Row{RowID: fileID, BookIDs: []string{bookID}, Risk: repairs.RiskLow}
	skip := func(kind, why string) (repairs.Row, error) {
		r.Skipped, r.SkipReason, r.Reason = kind, why, why
		r.Fingerprint = fhFingerprint(r)
		return r, nil
	}
	b, err := store.GetBookByID(bookID)
	if err != nil {
		return r, fmt.Errorf("read book %s: %w", bookID, err)
	}
	if b == nil || b.IsRetired() {
		return skip(fhSkipGone, "the book is no longer in the library")
	}
	r.Title = b.Title
	file, err := store.GetBookFileByID(bookID, fileID)
	if err != nil {
		return r, fmt.Errorf("read file record %s: %w", fileID, err)
	}
	if file == nil || file.Retired || file.FileHash == "" {
		return skip(fhSkipGone, "the file record is gone or has no checksum")
	}
	r.Current = map[string]string{"file_path": file.FilePath, "file_hash": file.FileHash,
		"file_size": strconv.FormatInt(file.FileSize, 10)}
	r.Evidence = []string{"file: " + file.FilePath}
	hash, size, class, err := fhJudge(ctx, file.FilePath, file.FileHash)
	resized := size != file.FileSize
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return skip(fhSkipNoFile, "the file is not on disk")
	case err != nil:
		return r, err
	case hash == file.FileHash && !resized:
		return skip(fhSkipRight, "the checksum is right")
	case hash == file.FileHash:
		class = fhClassSize
	case class == "" && resized:
		return skip(fhSkipSize, fmt.Sprintf("the file has %d bytes, the record says %d, and the checksum fits neither known "+
			"method: the content changed, and a library scan handles that", size, file.FileSize))
	case class == "":
		return skip(fhSkipChanged, "the file's content changed since its checksum was saved; a library scan handles that")
	}
	if resized {
		why, err := fhWrongAudio(store, file, hash, size)
		if err != nil {
			return r, err
		}
		if why != "" {
			return skip(fhSkipAudio, why)
		}
	}
	r.Class = class
	r.Proposed = map[string]string{"file_path": file.FilePath, "file_hash": hash, "file_size": strconv.FormatInt(size, 10)}
	switch class {
	case fhClassHead:
		r.Reason = "the saved checksum covers only the first megabyte of the file"
		if resized {
			r.Reason += ", and the saved size is not the file's"
			r.Risk = repairs.RiskReview
		}
	case fhClassWhole:
		r.Reason = "the saved checksum was made with another method"
	case fhClassSize:
		r.Reason = "the checksum is right, but the saved size is not the file's"
	}
	r.Detail = &fhDecision{file: *file, hash: hash, size: size}
	r.Fingerprint = fhFingerprint(r)
	return r, nil
}

// fhWrongAudio says why a row whose recorded size is not its file's may point at
// another part's audio, or "". A recorded size of 0 says nothing.
func fhWrongAudio(store OpsStore, file *database.BookFile, hash string, size int64) (string, error) {
	if file.FileSize == 0 {
		return "", nil
	}
	const held = "; the file may hold other audio, so the recorded size is kept as the clue to the right file"
	if d := size - file.FileSize; d > fhTagBytes || d < -fhTagBytes {
		return fmt.Sprintf("the file has %d bytes, the record says %d%s", size, file.FileSize, held), nil
	}
	rows, err := store.GetBookFiles(file.BookID)
	if err != nil {
		return "", fmt.Errorf("list files of book %s: %w", file.BookID, err)
	}
	for _, s := range rows {
		if s.ID == file.ID || s.Retired || s.FilePath == file.FilePath {
			continue
		}
		// Copies of one file share the wrong hash as well as the right one.
		if s.FileHash != "" && (s.FileHash == file.FileHash || s.FileHash == hash) {
			return "another file of this book has the same checksum: " + s.FilePath + held, nil
		}
		if s.FileSize == file.FileSize {
			return "another file of this book has the recorded size: " + s.FilePath + held, nil
		}
	}
	return "", nil
}

// fhJudge returns the right hash and the size of the file at path and, when
// stored is not that hash, the old algorithm that made stored from these same
// bytes ("" for none).
func fhJudge(ctx context.Context, path, stored string) (hash string, size int64, class string, err error) {
	before, err := os.Stat(path)
	if err != nil {
		return "", 0, "", err
	}
	if !before.Mode().IsRegular() {
		return "", 0, "", fmt.Errorf("%s is not a regular file", path)
	}
	size = before.Size()
	if hash, err = filehash.BookFileHash(path); err != nil {
		return "", 0, "", err
	}
	if hash != stored {
		if class, err = fhOldClass(ctx, path, size, stored); err != nil {
			return "", 0, "", err
		}
	}
	after, err := os.Stat(path)
	if err != nil {
		return "", 0, "", err
	}
	if after.Size() != size || !after.ModTime().Equal(before.ModTime()) || !os.SameFile(before, after) {
		return "", 0, "", fmt.Errorf("%s changed while it was read", path)
	}
	return hash, size, class, nil
}

func fhOldClass(ctx context.Context, path string, size int64, stored string) (string, error) {
	head, err := fhHeadHash(path)
	if err != nil {
		return "", err
	}
	if head == stored {
		return fhClassHead, nil
	}
	// At or below the threshold the right hash is the whole-file one.
	if size <= filehash.Threshold || ctx.Err() != nil {
		return "", ctx.Err()
	}
	whole, _, err := fileops.ComputeFileHashAndSize(path)
	if err != nil {
		return "", err
	}
	if whole == stored {
		return fhClassWhole, nil
	}
	return "", nil
}

func fhHeadHash(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, io.LimitReader(f, fhHeadBytes)); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func fhFingerprint(r repairs.Row) string {
	parts := []string{r.RowID, r.Class, r.Skipped, r.Current["file_path"], r.Current["file_hash"], r.Proposed["file_hash"], r.Proposed["file_size"]}
	if d, ok := r.Detail.(*fhDecision); ok {
		parts = append(parts, strconv.FormatInt(d.file.FileSize, 10), d.file.OriginalFileHash)
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\n")))
	return hex.EncodeToString(sum[:])[:32]
}

// Apply implements repairs.Fixer: one compare-and-set on the file row.
func (f *fileHashFixer) Apply(_ context.Context, w *repairs.Writer, fresh repairs.Row) error {
	d, ok := fresh.Detail.(*fhDecision)
	if !ok || d == nil {
		return fmt.Errorf("%s: row %s carries no decision", fileHashFixerID, fresh.RowID)
	}
	return w.SetFileHash(d.file.BookID, &d.file, d.hash, d.size)
}
