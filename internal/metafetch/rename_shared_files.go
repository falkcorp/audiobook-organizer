// file: internal/metafetch/rename_shared_files.go
// guid: 572dc6ec-59cc-49de-b469-2fceb5f9e3f3

package metafetch

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/organizer"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"
)

// fileSharers is who else names the files a rename is about to move, read
// before the move: afterwards an unanswered lookup could not stop anything.
type fileSharers struct {
	// rows are the other book_file rows by the path they name: other books',
	// trashed ones included, retired versions', and this book's own duplicates.
	rows map[string][]database.BookFile
	// books are the other books that own one of rows, or whose own path is a
	// moved file or the renamed book's path.
	books []string
	// self and selfPath are the renamed book and its path before the rename.
	self, selfPath string
}

// sharersOf reads who else names the sources of entries. An error means the
// rename must not start: moving a file whose other owners are unknown leaves
// them with nothing to play (#6119).
func (mfs *Service) sharersOf(book *database.Book, entries []FileRenameEntry) (*fileSharers, error) {
	s := &fileSharers{rows: map[string][]database.BookFile{}, self: book.ID, selfPath: book.FilePath}
	addBook := func(id string) {
		if id != "" && id != book.ID && !slices.Contains(s.books, id) {
			s.books = append(s.books, id)
		}
	}
	moving := make(map[string]bool, len(entries))
	for _, e := range entries {
		moving[e.SegmentID] = true
	}
	for _, e := range entries {
		rows, err := database.BookFileRowsAtPathStrict(mfs.db, e.SourcePath)
		if err != nil {
			return nil, fmt.Errorf("check who else uses %s before renaming it: %w", e.SourcePath, err)
		}
		for _, r := range rows {
			if moving[r.ID] {
				continue
			}
			s.rows[e.SourcePath] = append(s.rows[e.SourcePath], r)
			addBook(r.BookID)
		}
	}
	for _, p := range append(sourcePathsOf(entries), book.FilePath) {
		ids, err := mfs.bookIDsAtPath(p)
		if err != nil {
			return nil, fmt.Errorf("check which other books are at %s before renaming it: %w", p, err)
		}
		for _, id := range ids {
			addBook(id)
		}
	}
	return s, nil
}

// bookIDsAtPath lists every book at path, trashed ones included when the store
// can (a restore brings them back with that path).
func (mfs *Service) bookIDsAtPath(path string) ([]string, error) {
	if path == "" {
		return nil, nil
	}
	if all, ok := database.AsCapability[database.BookRowPathReader](mfs.db); ok {
		return all.BookIDsAtPath(path)
	}
	return mfs.db.LiveBookIDsAtPath(path)
}

func sourcePathsOf(entries []FileRenameEntry) []string {
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.SourcePath)
	}
	return out
}

// movedPath is where the audio of one file went.
type movedPath struct{ from, to string }

// movedPathsOf is every source path a rename emptied, with where its audio is
// now: the renamed files, and the ones quarantined because an identical file
// already sat at the target. quarantined reports whether there are any of the
// latter; the rename pipelines do not move the book's own path for those.
func movedPathsOf(res *RenameResult) (moves []movedPath, quarantined bool) {
	for _, e := range res.Succeeded {
		if e.SourcePath != e.TargetPath {
			moves = append(moves, movedPath{e.SourcePath, e.TargetPath})
		}
	}
	for _, r := range res.Resolutions {
		if r.Action == organizer.CollisionQuarantinedSource {
			moves = append(moves, movedPath{r.SourcePath, r.FinalTarget})
			quarantined = true
		}
	}
	return moves, quarantined
}

// followMovedFiles points every sharer at where the files went. It runs after
// the renamed book's own rows and path are written. Each failure is returned
// (and recorded for maintenance.repoint-unrecorded-renames) without stopping
// the rest.
func (mfs *Service) followMovedFiles(ctx context.Context, s *fileSharers, res *RenameResult) []error {
	moves, quarantined := movedPathsOf(res)
	if len(moves) == 0 {
		return nil
	}
	var errs []error
	history := map[string][]movedPath{}
	note := func(bookID string, m movedPath) {
		if bookID != s.self && !slices.Contains(history[bookID], m) {
			history[bookID] = append(history[bookID], m)
		}
	}
	for _, m := range moves {
		for _, r := range s.rows[m.from] {
			followed, err := mfs.followRow(ctx, r, m)
			if err != nil {
				errs = append(errs, err)
			} else if followed {
				note(r.BookID, m)
			}
		}
	}
	books := s.books
	if quarantined {
		books = append(slices.Clone(books), s.self)
	}
	for _, id := range books {
		m, err := mfs.followBook(ctx, s, id, moves)
		if err != nil {
			errs = append(errs, err)
		} else if m.to != "" && len(history[id]) == 0 {
			note(id, m)
		}
	}
	for id, ms := range history {
		for _, m := range ms {
			_ = mfs.db.RecordPathChange(&database.BookPathChange{BookID: id, OldPath: m.from, NewPath: m.to, ChangeType: "rename"})
		}
		renameSyncLog.Info("book %s follows %d file(s) that a rename of book %s moved",
			logger.SanitizeLogValue(id), len(ms), logger.SanitizeLogValue(s.self))
	}
	return errs
}

// followRow points one row at m.to, and reports whether it did. The row is re-read here: only its path
// changes, and a row that no longer names m.from is someone else's decision.
func (mfs *Service) followRow(ctx context.Context, r database.BookFile, m movedPath) (followed bool, err error) {
	itunes := ComputeITunesPath(m.to)
	rec := organizer.RenamePathWriteFailure{
		BookID: r.BookID, BookFileID: r.ID, OldPath: m.from, NewPath: m.to, NewITunesPath: itunes, SharesPath: true,
	}
	err = mfs.writeMovedPath(ctx, rec, func() error {
		fresh, err := mfs.db.GetBookFileByID(r.BookID, r.ID)
		if err != nil || fresh == nil || (fresh.FilePath != m.from && fresh.FilePath != m.to) {
			return err
		}
		followed = true
		if fresh.FilePath == m.to {
			return nil // an earlier attempt landed but reported a failure
		}
		fresh.FilePath, fresh.ITunesPath = m.to, itunes
		return mfs.db.UpdateBookFile(fresh.ID, fresh)
	})
	if err != nil {
		return false, fmt.Errorf("record moved file %s of book %s at %s: %w", r.ID, r.BookID, m.to, err)
	}
	return followed, nil
}

// followBook moves book id's own path when the rename took the file or the
// folder it names. The zero movedPath means the path stays.
func (mfs *Service) followBook(ctx context.Context, s *fileSharers, id string, moves []movedPath) (movedPath, error) {
	b, err := mfs.db.GetBookByID(id)
	if err != nil {
		return movedPath{}, fmt.Errorf("read book %s, which shares a renamed file: %w", id, err)
	}
	if b == nil || b.FilePath == "" {
		return movedPath{}, nil
	}
	to, err := mfs.followedBookPath(s, b, moves)
	if err != nil {
		return movedPath{}, fmt.Errorf("find the new path of book %s, which shares a renamed file: %w", id, err)
	}
	if to == b.FilePath {
		return movedPath{}, nil
	}
	m := movedPath{b.FilePath, to}
	rec := organizer.RenamePathWriteFailure{BookID: id, OldPath: m.from, NewPath: m.to, SharesPath: true}
	return m, mfs.persistMovedBookPath(ctx, b, rec)
}

// followedBookPath is b's path after moves. A path that is a moved file is that
// file's new place. A path that is a folder the files left stays while the
// folder still holds a file of b, or, for a book without records, any audio.
func (mfs *Service) followedBookPath(s *fileSharers, b *database.Book, moves []movedPath) (string, error) {
	var landed []string
	for _, m := range moves {
		if m.from == b.FilePath {
			return m.to, nil
		}
		if pathutil.IsWithin(m.from, b.FilePath) {
			landed = append(landed, m.to)
		}
	}
	if len(landed) == 0 {
		return b.FilePath, nil
	}
	rows, err := mfs.db.GetBookFiles(b.ID)
	if err != nil {
		return "", err
	}
	if len(rows) == 0 {
		held, err := holdsAudio(b.FilePath)
		if err != nil || held {
			return b.FilePath, err
		}
	} else {
		database.SortBookFilesForPlay(rows)
		landed = landed[:0]
		for _, r := range rows {
			if pathutil.IsWithin(r.FilePath, b.FilePath) {
				return b.FilePath, nil
			}
			if slices.ContainsFunc(moves, func(m movedPath) bool { return m.to == r.FilePath }) {
				landed = append(landed, r.FilePath)
			}
		}
		if len(landed) == 0 {
			return b.FilePath, nil
		}
	}
	// Two entries that shared a folder keep sharing it.
	if b.FilePath == s.selfPath && b.ID != s.self {
		self, err := mfs.db.GetBookByID(s.self)
		if err != nil {
			return "", err
		}
		if self != nil && !slices.Contains(landed, self.FilePath) &&
			!slices.ContainsFunc(landed, func(p string) bool { return !pathutil.IsWithin(p, self.FilePath) }) {
			return self.FilePath, nil
		}
	}
	return organizer.BookPathForFiles(mfs.db, b.ID, landed, rows), nil
}

// holdsAudio reports whether any audio file is left below dir. A folder that is
// gone holds none.
func holdsAudio(dir string) (bool, error) {
	exts, found := config.SupportedExtensionSet(), false
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && exts.MatchPath(p) {
			found = true
			return fs.SkipAll
		}
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return found, err
}
