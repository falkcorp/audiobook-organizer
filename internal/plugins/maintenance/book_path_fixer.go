// file: internal/plugins/maintenance/book_path_fixer.go
// guid: adaa17df-cadb-4ae5-a825-5871038d0919

package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sync/errgroup"

	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/organizer"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
	"github.com/falkcorp/audiobook-organizer/internal/util"
)

// bookPathFixerID is the Repairs-lane id of the book-path fixer.
const bookPathFixerID = "maintenance.book-path"

// Skip kinds and classes of a book-path row.
const (
	bpSkipGone   = "gone"
	bpSkipFine   = "already_right"
	bpSkipFile   = "path_is_a_file"
	bpSkipAbsent = "no_file_on_disk"
	bpSkipTaken  = "path_taken"
	bpSkipError  = "error"

	bpClassShared    = "shared_folder"
	bpClassGone      = "path_gone"
	bpClassElsewhere = "files_elsewhere"
)

// bookPathFixer points a book at its own files again when the path stored on
// the book is a folder it shares with other books, a folder its files are not
// in, or nothing at all.
//
// WHY IT MATTERS. Much of the app finds a book by its path: the scan, the
// chapter reader, the lock an edit takes. Of 61 books stored at one author
// folder a lookup returns one, so the scan could not read the others and left
// their folder for review every time. On 2026-12-31 that was so for 1,902 books
// (issue 5920), about 530 of them with a path this can set.
//
// WHICH BOOKS. Not trashed or merged away, with file records of which at least
// one is on disk. A path that is one of the records, or a folder that holds all
// of them and is no other book's path, is right. A path that is some other FILE
// is listed and left alone: there the record may be the wrong half
// (repoint-missing-to-folder-audio mends the case where the record's file is gone).
//
// THE NEW PATH is organizer.BookPathForFiles, the rule a rename follows: the one
// file, else the files' folder when no other book is in it, else the first file.
//
// WHICH NEED A LOOK. A book some of whose files are gone, are recorded by another
// book too, or lie in several folders; and a book whose old folder holds audio
// it has no record of.
//
// Apply writes the path (journaled, undoable) and has the store recompute the
// totals, which count the files of the book's folder. No file is read, moved or
// renamed and no file record changes.
type bookPathFixer struct{ p *Plugin }

func newBookPathFixer(p *Plugin) *bookPathFixer { return &bookPathFixer{p: p} }

var (
	_ repairs.Fixer              = (*bookPathFixer)(nil)
	_ repairs.ITunesDatabaseOnly = (*bookPathFixer)(nil)
)

func (f *bookPathFixer) ID() string    { return bookPathFixerID }
func (f *bookPathFixer) Title() string { return "Fix books stored at the wrong path" }
func (f *bookPathFixer) Description() string {
	return "Some books are stored at a folder they share with other books, or at a path where their files are not. " +
		"The scan can't read such a book. Apply points each one at its own file, or at its own folder when nothing " +
		"else is in it. Books with missing files, files another book also has, or files in several folders are " +
		"listed for review. It moves and changes no files. Run the trial first."
}

// Meta implements repairs.Fixer.
func (f *bookPathFixer) Meta() repairs.Meta {
	return repairs.Meta{
		Group:   repairs.GroupFiles,
		Rank:    6,
		Summary: "Points books at their own files when their stored path is shared or gone.",
	}
}

// Writes implements repairs.Fixer: Journal (operations) and Recompute beside Modify.
func (f *bookPathFixer) Writes() []bookres.Resource {
	return []bookres.Resource{bookres.Operations}
}

// ITunesDatabaseOnly implements repairs.ITunesDatabaseOnly (owner,
// 2026-12-19: any fixer that writes no file). A book under
// books/itunes is pointed at a file it already has a record of, so no only copy
// loses the entry that names it.
func (f *bookPathFixer) ITunesDatabaseOnly() bool { return true }

func (f *bookPathFixer) store(ctx context.Context) (OpsStore, error) {
	st := f.p.fixerStores(ctx)
	if st == nil || st.OpsStore() == nil {
		return nil, fmt.Errorf("database not initialized")
	}
	return st.OpsStore(), nil
}

// Plan implements repairs.Fixer. It writes nothing. Two in-memory list reads
// pick the candidates; each of those then costs a few stats and lookups, so they
// run in a pool. A candidate is only read, so the workers share nothing.
func (f *bookPathFixer) Plan(ctx context.Context, _ json.RawMessage, _ repairs.Reporter) ([]repairs.Row, error) {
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
	paths := make(map[string][]string, len(books))
	for i := range cores {
		if !cores[i].Retired && cores[i].FilePath != "" {
			paths[cores[i].BookID] = append(paths[cores[i].BookID], cores[i].FilePath)
		}
	}
	at := make(map[string]int, len(books))
	for i := range books {
		if !books[i].IsRetired() {
			at[books[i].FilePath]++
		}
	}
	var picked []*database.BookCore
	for i := range books {
		b := &books[i]
		if own := paths[b.ID]; !b.IsRetired() && len(own) > 0 && !bpRight(b.FilePath, own, at[b.FilePath] > 1) {
			picked = append(picked, b)
		}
	}
	rows := make([]repairs.Row, len(picked))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(runtime.NumCPU())
	for i, b := range picked {
		g.Go(func() error {
			if err := gctx.Err(); err != nil {
				return err
			}
			row, err := bpRow(store, b.ID, b.Title, false)
			if err != nil {
				row = repairs.Row{RowID: b.ID, BookIDs: []string{b.ID}, Title: b.Title, Risk: repairs.RiskReview,
					Skipped: bpSkipError, SkipReason: err.Error(), Reason: err.Error()}
				row.Fingerprint = bfsFingerprint(row, "error")
			}
			rows[i] = row
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(rows, func(r repairs.Row) bool {
		return r.Skipped == bpSkipFine || r.Skipped == bpSkipGone || r.Skipped == bpSkipAbsent
	}), nil
}

// bpRight reports whether path fits a book with these files: it is one of them,
// or a folder that holds them all and is no other book's path.
func bpRight(path string, files []string, shared bool) bool {
	if slices.Contains(files, path) {
		return true
	}
	return path != "" && !shared && !slices.ContainsFunc(files, func(f string) bool { return !pathutil.IsWithin(f, path) })
}

// Replan implements repairs.Fixer: the same decision on the book as it is now.
// The last of several books at one folder has it to itself once the others were
// moved off it, and still does not belong there: their files are in it.
func (f *bookPathFixer) Replan(ctx context.Context, _ json.RawMessage, planned repairs.Row, _ repairs.Reporter) (repairs.Row, error) {
	store, err := f.store(ctx)
	if err != nil {
		return repairs.Row{}, err
	}
	return bpRow(store, planned.RowID, planned.Title, planned.Class == bpClassShared)
}

// bpDecision is what Apply writes for one row.
type bpDecision struct{ bookID, oldPath, newPath string }

// bpRow decides one book from its stored row, its file rows and the disk.
// wasShared: other books were stored at its path when the plan was made.
func bpRow(store OpsStore, id, title string, wasShared bool) (repairs.Row, error) {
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
		return skip(bpSkipGone, "the book is no longer in the library")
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
	lookup, ok := database.AsCapability[organizer.BookPathStore](store)
	if !ok {
		return r, errors.New("the store cannot list every file record at a path")
	}
	files, err := store.GetBookFiles(id)
	if err != nil {
		return r, fmt.Errorf("read files of %s: %w", id, err)
	}
	present, gone, err := bpOnDisk(files)
	if err != nil {
		return r, err
	}
	if len(present) == 0 {
		return skip(bpSkipAbsent, "none of the book's files is on disk")
	}
	others, err := bpOthersAt(store, lookup, id, b.FilePath)
	if err != nil {
		return r, err
	}
	if bpRight(b.FilePath, present, wasShared || others > 0) {
		return skip(bpSkipFine, "the book is stored where its files are")
	}

	var doubts []string
	info, err := os.Stat(b.FilePath)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		r.Class, r.Reason = bpClassGone, "nothing is at the book's stored path"
	case err != nil:
		return r, fmt.Errorf("look at the path of %s: %w", id, err)
	case !info.IsDir():
		return skip(bpSkipFile, "the stored path is a file the book has no record of; its record may be the wrong one")
	case bpRight(b.FilePath, present, false):
		r.Class, r.Reason = bpClassShared, fmt.Sprintf("the book is stored at a folder %d other book(s) are stored at too", others)
	default:
		r.Class, r.Reason = bpClassElsewhere, "the book's files are not in the folder it is stored at"
		if others == 0 {
			stray, err := bpUnrecordedAudio(b.FilePath, present)
			if err != nil {
				return r, err
			}
			if stray != "" {
				doubts = append(doubts, "its present folder holds audio it has no record of: "+filepath.Base(stray))
			}
		}
	}

	d := &bpDecision{bookID: id, oldPath: b.FilePath, newPath: organizer.BookPathForFiles(lookup, id, present, files)}
	if d.newPath == d.oldPath {
		return skip(bpSkipFine, "the book is stored where its files are")
	}
	taken, err := bpOthersAt(store, lookup, id, d.newPath)
	if err != nil {
		return r, err
	}
	if taken > 0 {
		return skip(bpSkipTaken, "another book is stored at "+d.newPath)
	}
	if gone > 0 {
		doubts = append(doubts, fmt.Sprintf("%d of its %d files are not on disk", gone, gone+len(present)))
	}
	home := d.newPath
	if home == present[0] {
		home = filepath.Dir(home)
	}
	if slices.ContainsFunc(present, func(p string) bool { return !pathutil.IsWithin(p, home) }) {
		doubts = append(doubts, "its files are in several folders")
	}
	shared, err := bpAlsoRecorded(store, lookup, id, present)
	if err != nil {
		return r, err
	}
	if shared != "" {
		doubts = append(doubts, "another book has a record of "+filepath.Base(shared))
	}
	r.Current = map[string]string{"file_path": d.oldPath}
	r.Proposed = map[string]string{"file_path": d.newPath}
	r.Evidence = append([]string{fmt.Sprintf("%d file(s) on disk", len(present))}, doubts...)
	if len(doubts) > 0 {
		r.Risk = repairs.RiskReview
		r.Reason += "; check first: " + doubts[0]
	}
	r.Detail = d
	r.Fingerprint = bfsFingerprint(r, strings.Join([]string{d.oldPath, d.newPath, string(r.Risk),
		strconv.Itoa(len(present)), strconv.Itoa(gone)}, "\n"))
	return r, nil
}

// bpOnDisk are the recorded files that are on disk, in natural order, and how
// many are not. The Missing flag goes stale both ways, so the disk is asked.
func bpOnDisk(files []database.BookFile) (present []string, gone int, err error) {
	for _, bf := range files {
		if bf.FilePath == "" {
			continue
		}
		switch _, err := os.Stat(bf.FilePath); {
		case errors.Is(err, fs.ErrNotExist):
			gone++
		case err != nil:
			return nil, 0, fmt.Errorf("look at a file of %s: %w", bf.BookID, err)
		default:
			present = append(present, bf.FilePath)
		}
	}
	slices.SortFunc(present, util.CompareNatural)
	return slices.Compact(present), gone, nil
}

// bpOthersAt counts the other books of the library stored at path. The index
// still names merged-away books, which are not in the library.
func bpOthersAt(store OpsStore, lookup organizer.BookPathStore, id, path string) (int, error) {
	if path == "" {
		return 0, nil
	}
	ids, err := lookup.LiveBookIDsAtPath(path)
	if err != nil {
		return 0, fmt.Errorf("books at %s: %w", path, err)
	}
	n := 0
	for _, other := range ids {
		in, err := bpInLibrary(store, id, other)
		if err != nil {
			return 0, err
		}
		if in {
			n++
		}
	}
	return n, nil
}

// bpAlsoRecorded is the first of files another book of the library has a record
// of, or "".
func bpAlsoRecorded(store OpsStore, lookup organizer.BookPathStore, id string, files []string) (string, error) {
	for _, path := range files {
		rows, err := lookup.BookFilesAtPath(path)
		if err != nil {
			return "", fmt.Errorf("file records at %s: %w", path, err)
		}
		for i := range rows {
			in, err := bpInLibrary(store, id, rows[i].BookID)
			if err != nil {
				return "", err
			}
			if in {
				return path, nil
			}
		}
	}
	return "", nil
}

// bpInLibrary reports whether other is another book than id, and not put away.
func bpInLibrary(store OpsStore, id, other string) (bool, error) {
	if other == id {
		return false, nil
	}
	b, err := store.GetBookByID(other)
	if err != nil {
		return false, fmt.Errorf("read book %s: %w", other, err)
	}
	return b != nil && !b.IsRetired(), nil
}

// bpUnrecordedAudio is the first audio file under dir that is not one of files,
// or "".
func bpUnrecordedAudio(dir string, files []string) (string, error) {
	audio, found := config.SupportedExtensionSet(), ""
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() && audio.MatchPath(p) && !slices.Contains(files, p) {
			found = p
			return fs.SkipAll
		}
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("read folder: %w", err)
	}
	return found, nil
}

// Apply implements repairs.Fixer. The path is a compare-and-set under the write
// lock. A failed recompute leaves the path right and only the totals old.
func (f *bookPathFixer) Apply(_ context.Context, w *repairs.Writer, fresh repairs.Row) error {
	d, ok := fresh.Detail.(*bpDecision)
	if !ok || d == nil {
		return fmt.Errorf("%s: row %s carries no decision", bookPathFixerID, fresh.RowID)
	}
	err := w.Step(d.bookID, undo.ChangeTypeBookPathUpdate, "file_path", d.oldPath, d.newPath, func() error {
		_, err := w.Modify(d.bookID, func(b *database.Book) error {
			if b.IsRetired() || b.FilePath != d.oldPath {
				return fmt.Errorf("%w: book %s was changed", repairs.ErrChangedSincePlan, d.bookID)
			}
			b.FilePath = d.newPath
			return nil
		})
		return err
	})
	if err != nil {
		return err
	}
	if err := w.Recompute(d.bookID); err != nil {
		return fmt.Errorf("%w: book %s has its path but not its totals: %w", repairs.ErrPartiallyApplied, logger.SanitizeLogValue(d.bookID), err)
	}
	return nil
}
