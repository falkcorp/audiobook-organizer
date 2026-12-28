// file: internal/plugins/maintenance/book_folder_size_fixer.go
// guid: 3f7c0a94-1d5e-4b62-8a3d-e90b6c47f215

package maintenance

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
)

// bookFolderSizeFixerID is the Repairs-lane id of the folder-and-size fixer.
const bookFolderSizeFixerID = "maintenance.book-folder-size"

// Skip kinds and classes of a folder-and-size row.
const (
	bfsSkipGone  = "gone"
	bfsSkipFine  = "already_right"
	bfsSkipError = "error"

	// bfsClassFolder: the folder and the size are set. bfsClassSize: only the
	// size, because the folder is not this book's alone (or already right).
	bfsClassFolder = "folder_and_size"
	bfsClassSize   = "size_only"
	// bfsClassCheck: the files may not be the parts of one book (bfsDoubt), so
	// their sum may be wrong too. Graded for review.
	bfsClassCheck = "check_files"
)

// bookFolderSizeFixer repairs books of several files that a rescan left with
// the path and size of ONE file.
//
// WHY THESE BOOKS EXIST. The scanner names a multi-file book by its first file,
// and until 2026-12-24 a rescan copied that file's path and size over the row:
// a 56-file book went from its folder to "file 01" and from 490 MB to 9 MB
// (scanner.keepWholeBookFields stops it now). The file rows were never touched,
// so they say what the book's totals are.
//
// WHICH BOOKS. Not trashed or merged away, two or more file rows, a stored size
// equal to exactly one of those rows' and smaller than the sum the store itself
// would compute (database.OwnFolderFiles, so copies are not counted twice). The
// folder is proposed only when the stored path is one of the rows, every row
// sits directly in that folder, and the folder on disk holds nothing else: no
// subfolder, no file of another book, no other book at that path. Otherwise a
// book beside others would claim the folder, so only its size is set.
//
// WHICH NEED A LOOK. A book whose stored size is one file's may hold that whole
// book twice, and then the sum is the wrong number: on 2026-12-25 about 100 of
// 4,885 rows were such books, and 560 had files that are missing or have no
// length. bfsDoubt puts those in their own class, graded for review.
//
// Apply writes the path (journaled, undoable) and then has the store recompute
// size and duration from the rows. No file is moved, read or renamed.
//
// CONCURRENCY. The plan is two in-memory list reads; only the few candidates
// cost a store read and a directory listing, so there is no pool.
type bookFolderSizeFixer struct{ p *Plugin }

func newBookFolderSizeFixer(p *Plugin) *bookFolderSizeFixer { return &bookFolderSizeFixer{p: p} }

var _ repairs.Fixer = (*bookFolderSizeFixer)(nil)

func (f *bookFolderSizeFixer) ID() string    { return bookFolderSizeFixerID }
func (f *bookFolderSizeFixer) Title() string { return "Fix books showing one file's path and size" }
func (f *bookFolderSizeFixer) Description() string {
	return "A rescan used to give a book made of several files the path and size of its first file. This lists " +
		"those books. Apply points each one at its folder again, unless the folder also holds something else, and " +
		"recalculates its size and length from its files. Books whose files may be copies, or are missing or have no " +
		"length, are listed apart as check_files. It moves and changes no files. Run the trial first."
}

// Meta implements repairs.Fixer.
func (f *bookFolderSizeFixer) Meta() repairs.Meta {
	return repairs.Meta{
		Group:   repairs.GroupFiles,
		Rank:    3,
		Summary: "Restores the folder and total size of books a rescan reduced to one file.",
	}
}

// Writes implements repairs.Fixer: Journal (operations) and Recompute beside Modify.
func (f *bookFolderSizeFixer) Writes() []bookres.Resource {
	return []bookres.Resource{bookres.Operations}
}

func (f *bookFolderSizeFixer) store(ctx context.Context) (OpsStore, error) {
	st := f.p.fixerStores(ctx)
	if st == nil || st.OpsStore() == nil {
		return nil, fmt.Errorf("database not initialized")
	}
	return st.OpsStore(), nil
}

// Plan implements repairs.Fixer. It writes nothing.
func (f *bookFolderSizeFixer) Plan(ctx context.Context, _ json.RawMessage, _ repairs.Reporter) ([]repairs.Row, error) {
	store, err := f.store(ctx)
	if err != nil {
		return nil, err
	}
	books, err := store.GetAllBooksCore(0, 0)
	if err != nil {
		return nil, fmt.Errorf("list books: %w", err)
	}
	cores, err := store.GetAllBookFilesCore()
	if err != nil {
		return nil, fmt.Errorf("list book files: %w", err)
	}
	sizes := make(map[string][]int64, len(books))
	for i := range cores {
		if !cores[i].Retired {
			sizes[cores[i].BookID] = append(sizes[cores[i].BookID], cores[i].FileSize)
		}
	}
	var rows []repairs.Row
	for i := range books {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		b := &books[i]
		if b.IsRetired() || b.FileSize == nil || !oneOfSeveral(*b.FileSize, sizes[b.ID]) {
			continue
		}
		row, err := bfsRow(store, b.ID, b.Title)
		if err != nil {
			row = repairs.Row{RowID: b.ID, BookIDs: []string{b.ID}, Title: b.Title, Risk: repairs.RiskReview,
				Skipped: bfsSkipError, SkipReason: err.Error(), Reason: err.Error()}
			row.Fingerprint = bfsFingerprint(row, "error")
		}
		if row.Skipped == bfsSkipFine {
			continue // copies, or a book gone since the list was read
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// oneOfSeveral reports whether size is that of exactly one of two or more files.
func oneOfSeveral(size int64, files []int64) bool {
	n := 0
	for _, s := range files {
		if s == size {
			n++
		}
	}
	return size > 0 && len(files) > 1 && n == 1
}

// Replan implements repairs.Fixer: the same decision on the book as it is now.
func (f *bookFolderSizeFixer) Replan(ctx context.Context, _ json.RawMessage, planned repairs.Row, _ repairs.Reporter) (repairs.Row, error) {
	store, err := f.store(ctx)
	if err != nil {
		return repairs.Row{}, err
	}
	return bfsRow(store, planned.RowID, planned.Title)
}

// bfsDecision is what Apply writes for one row. newPath is oldPath when only
// the size is wrong.
type bfsDecision struct {
	bookID           string
	oldPath, newPath string
	oldSize          int64
}

// bfsRow decides one book from its stored row, its file rows and its folder.
func bfsRow(store OpsStore, id, title string) (repairs.Row, error) {
	r := repairs.Row{RowID: id, BookIDs: []string{id}, Title: title, Risk: repairs.RiskLow}
	skip := func(kind, why string) (repairs.Row, error) {
		r.Skipped, r.SkipReason, r.Reason = kind, why, why
		r.Fingerprint = bfsFingerprint(r, "")
		return r, nil
	}
	b, err := store.GetBookByID(id)
	if err != nil {
		return r, fmt.Errorf("read book %s: %w", id, err)
	}
	if b == nil || b.IsRetired() {
		return skip(bfsSkipGone, "the book is no longer in the library")
	}
	r.Title = b.Title
	if b.AuthorID != nil {
		a, err := store.GetAuthorByID(*b.AuthorID)
		if err != nil {
			return r, fmt.Errorf("read author of %s: %w", id, err)
		}
		if a != nil {
			r.Author = a.Name
		}
	}
	files, err := store.GetBookFiles(id)
	if err != nil {
		return r, fmt.Errorf("read files of %s: %w", id, err)
	}
	sizes := make([]int64, len(files))
	for i := range files {
		sizes[i] = files[i].FileSize
	}
	if b.FileSize == nil || !oneOfSeveral(*b.FileSize, sizes) {
		return skip(bfsSkipFine, "the book's size is not that of one of its files")
	}
	folder, why, err := bfsFolder(store, b, files)
	if err != nil {
		return r, err
	}
	d := &bfsDecision{bookID: id, oldPath: b.FilePath, newPath: b.FilePath, oldSize: *b.FileSize}
	r.Class = bfsClassSize
	if folder != "" {
		d.newPath, r.Class = folder, bfsClassFolder
	}
	after := *b
	after.FilePath = d.newPath
	var total int64
	counted := database.OwnFolderFiles(&after, files)
	for i := range counted {
		total += counted[i].FileSize
	}
	if total <= d.oldSize {
		return skip(bfsSkipFine, "the book's other files are copies; its size is right")
	}
	r.Current = map[string]string{"file_path": d.oldPath, "file_size": strconv.FormatInt(d.oldSize, 10)}
	// The path is proposed even when it stays: a field missing from Proposed
	// reads as cleared.
	r.Proposed = map[string]string{"file_path": d.newPath, "file_size": strconv.FormatInt(total, 10)}
	r.Reason = fmt.Sprintf("the book has %d files but shows the size of one of them", len(files))
	r.Evidence = []string{fmt.Sprintf("%d of its %d files count toward the total", len(counted), len(files))}
	if why != "" {
		r.Evidence = append(r.Evidence, "the path stays: "+why)
	}
	if doubt := bfsDoubt(counted); doubt != "" {
		r.Class, r.Risk = bfsClassCheck, repairs.RiskReview
		r.Evidence = append(r.Evidence, "check the files first: "+doubt)
	}
	r.Detail = d
	r.Fingerprint = bfsFingerprint(r, strings.Join([]string{d.oldPath, d.newPath,
		strconv.FormatInt(d.oldSize, 10), strconv.FormatInt(total, 10), strconv.Itoa(len(files))}, "\n"))
	return r, nil
}

// bfsDoubt says why the counted files may not be the parts of one book, or "".
// It is a hint for the reader, not proof: parts cut to one length look like
// copies. The cut-offs were set on the 4,885 rows of 2026-12-25.
func bfsDoubt(files []database.BookFile) string {
	type part struct {
		track, disc, sec int
		size             int64
	}
	parts := make([]part, 0, len(files))
	var missing, noLength, sum, longest int
	formats := map[string]bool{}
	for i := range files {
		sec, known := files[i].DurationSec()
		if files[i].Missing {
			missing++
		} else if !known || sec <= 0 {
			noLength++
		}
		formats[strings.ToLower(filepath.Ext(files[i].FilePath))] = true
		sum, longest = sum+sec, max(longest, sec)
		parts = append(parts, part{files[i].TrackNumber, files[i].DiscNumber, sec, files[i].FileSize})
	}
	apart := func(a, b int64) int64 { return max(a, b) - min(a, b) }
	switch {
	case missing > 0:
		return fmt.Sprintf("%d of them are missing", missing)
	case noLength > 0:
		return fmt.Sprintf("%d of them have no length", noLength)
	case len(formats) > 1:
		return "they are of different formats"
	case len(parts) == 2 && (apart(int64(parts[0].sec), int64(parts[1].sec)) <= 30 ||
		apart(parts[0].size, parts[1].size) <= parts[0].size/2000):
		return "the two are alike, so one may be a copy"
	// A short main file far longer than the rest is a book with its credits.
	case len(parts) > 2 && longest*5 >= (sum-longest)*4 && (longest*4 <= (sum-longest)*5 || longest >= 5*3600):
		return "one is about as long as all the others together, or longer, so it may be the whole book"
	}
	bySec := slices.SortedFunc(slices.Values(parts), func(a, b part) int { return cmp.Compare(a.sec, b.sec) })
	for i := 1; i < len(bySec); i++ {
		a, b := bySec[i-1], bySec[i]
		if a.sec >= 4*3600 && b.sec-a.sec <= 1 && apart(a.size, b.size) <= b.size/100 {
			return "two long ones are alike, so one may be a copy"
		}
	}
	slices.SortFunc(parts, func(a, b part) int {
		return cmp.Or(cmp.Compare(a.disc, b.disc), cmp.Compare(a.track, b.track), cmp.Compare(a.sec, b.sec))
	})
	numbers, twins := 1, 0
	for i := 1; i < len(parts); i++ {
		a, b := parts[i-1], parts[i]
		if a.disc != b.disc || a.track != b.track {
			numbers++
		} else if b.sec-a.sec <= 1 {
			twins++
		}
	}
	// Files that share one track number are not numbered at all.
	if len(parts) > 2 && numbers*2 >= len(parts) && twins*3 >= len(parts) {
		return "many of them come twice"
	}
	return ""
}

// bfsFolder is the folder the book's path should be, or "" and why it stays.
func bfsFolder(store OpsStore, b *database.Book, files []database.BookFile) (folder, why string, err error) {
	dir, named := filepath.Dir(b.FilePath), false
	own := make(map[string]bool, len(files))
	for i := range files {
		if filepath.Dir(files[i].FilePath) != dir {
			return "", "its files are not all in one folder", nil
		}
		named = named || files[i].FilePath == b.FilePath
		own[files[i].FilePath] = true
	}
	if !named {
		return "", "it is not the path of one of its files", nil
	}
	at, err := store.LiveBookIDsAtPath(dir)
	if err != nil {
		return "", "", fmt.Errorf("books at %s: %w", dir, err)
	}
	for _, id := range at {
		if id != b.ID {
			return "", "another book is stored at the folder", nil
		}
	}
	atPath, ok := database.AsCapability[leftoverPathRowsReader](store)
	if !ok {
		return "", "", fmt.Errorf("the store cannot list every file record at a path")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", "", fmt.Errorf("read folder: %w", err)
	}
	for _, e := range entries {
		path := filepath.Join(dir, e.Name())
		switch {
		case e.IsDir():
			return "", "the folder has subfolders", nil
		case own[path]:
			continue
		}
		// Every row at the path, a merged-away version's included: its file is
		// still another book's.
		rows, err := atPath.BookFilesAtPath(path)
		if err != nil {
			return "", "", fmt.Errorf("file records at %s: %w", path, err)
		}
		for i := range rows {
			if rows[i].BookID != b.ID {
				return "", "the folder holds a file of another book", nil
			}
		}
	}
	return dir, "", nil
}

func bfsFingerprint(r repairs.Row, extra string) string {
	sum := sha256.Sum256([]byte(r.RowID + "\n" + r.Class + "\n" + r.Skipped + "\n" + extra))
	return hex.EncodeToString(sum[:])[:32]
}

// Apply implements repairs.Fixer. The path is a compare-and-set under the write
// lock. The recompute runs second, since the rows that count depend on the
// book's folder; when it fails the row is still listed (its size is still one
// file's), so a new plan finishes it.
func (f *bookFolderSizeFixer) Apply(_ context.Context, w *repairs.Writer, fresh repairs.Row) error {
	d, ok := fresh.Detail.(*bfsDecision)
	if !ok || d == nil {
		return fmt.Errorf("%s: row %s carries no decision", bookFolderSizeFixerID, fresh.RowID)
	}
	moved := d.newPath != d.oldPath
	set := func() error {
		_, err := w.Modify(d.bookID, func(b *database.Book) error {
			if b.IsRetired() || b.FilePath != d.oldPath || b.FileSize == nil || *b.FileSize != d.oldSize {
				return fmt.Errorf("%w: book %s was changed", repairs.ErrChangedSincePlan, d.bookID)
			}
			b.FilePath = d.newPath
			return nil
		})
		return err
	}
	var err error
	if moved {
		err = w.Step(d.bookID, undo.ChangeTypeBookPathUpdate, "file_path", d.oldPath, d.newPath, set)
	} else {
		err = set()
	}
	if err != nil {
		return err
	}
	if err := w.Recompute(d.bookID); err != nil {
		if moved {
			return fmt.Errorf("%w: book %s has its folder back but not its size: %w", repairs.ErrPartiallyApplied, logger.SanitizeLogValue(d.bookID), err)
		}
		return err
	}
	return nil
}
