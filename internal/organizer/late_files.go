// file: internal/organizer/late_files.go
// guid: 70bd2a01-a780-4bea-baab-164f7f2ffc0d

package organizer

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/policy"
	"github.com/oklog/ulid/v2"
)

// lateFileWindow is how long after a scan recorded a file it may still be added
// to the library copy by itself. It covers a server that was down or an audio
// check that had to be repeated. Anything older was left out for some reason
// this code cannot know, and is a reviewed repair.
const lateFileWindow = 72 * time.Hour

const lateFileWorkers = 8

// PathHistoryReader is the one read that proves which book a library copy was
// made from. It is not part of Store, which every organize caller implements.
type PathHistoryReader interface {
	GetBookPathHistory(bookID string) ([]database.BookPathChange, error)
}

// addLateFiles brings files that arrived after their book was organized into
// the library copy.
//
// Organizing a book from an import folder makes a copy in the library and hides
// the original (organized_source). When more of the book arrives later, the
// scan rightly adds the files to the original, but the filter skips a hidden
// original, so until 2026-12-24 the listed copy stayed partial for good and the
// whole book was hidden behind it.
//
// It runs only for the books of a post-scan pass (Request.KeepPlacedBooks with
// BookIDs). books are that pass's candidates.
func (orgSvc *Service) addLateFiles(ctx context.Context, books []database.Book, req *Request, log logger.Logger) {
	root := libroot.Dir()
	if root == "" {
		return
	}
	gate := &audioGate{svc: orgSvc, probesLeft: maxAudioGateProbesPerRun}
	var g errgroup.Group
	g.SetLimit(lateFileWorkers)
	for i := range books {
		b := &books[i]
		if ctx.Err() != nil {
			break
		}
		if b.IsSoftDeleted() || b.LibraryState == nil || *b.LibraryState != "organized_source" || bookIsInLibrary(b, root) {
			continue
		}
		g.Go(func() error {
			// Unlocked look first: almost no book has late files.
			rows, err := orgSvc.db.GetBookFiles(b.ID)
			if err != nil || len(lateRows(rows)) == 0 {
				return nil
			}
			if req.LockBooksAgainstScan {
				release, err := orgSvc.lockBatchBook(b, "", func(ids []string) (func(), error) { return booklock.Hold(ctx, ids...) })
				if err != nil {
					log.Warn("Organize: late files of %s not added to its library copy, the book is busy: %v", b.ID, err)
					return nil
				}
				defer release()
			}
			if req.RequireReadableAudio {
				if why := gate.heldReason(b, log); why != "" {
					log.Warn("Organize: late files of %s not added to its library copy: %s", b.ID, why)
					return nil
				}
			}
			n, err := orgSvc.addLateFilesToCopy(b.ID, root, log)
			switch {
			case err != nil:
				log.Warn("Organize: late files of %s not added to its library copy: %v", b.ID, err)
			case n > 0:
				log.Info("Organize: added %d late file(s) of %s to its library copy", n, b.ID)
			}
			return nil
		})
	}
	_ = g.Wait()
}

// lateRows are the present rows recorded within lateFileWindow.
func lateRows(rows []database.BookFile) []database.BookFile {
	since := time.Now().Add(-lateFileWindow)
	var out []database.BookFile
	for _, r := range rows {
		if !r.Missing && r.FilePath != "" && r.CreatedAt.After(since) {
			out = append(out, r)
		}
	}
	return out
}

// addLateFilesToCopy is addLateFiles for one book, which the caller holds. It
// adds nothing unless the library copy is still exactly what was made from the
// files the book had then: a copy that was joined, trimmed or renumbered since
// is somebody's repair, and files taken off it must not come back.
func (orgSvc *Service) addLateFilesToCopy(sourceID, root string, log logger.Logger) (int, error) {
	source, err := orgSvc.db.GetBookByID(sourceID)
	if err != nil || source == nil || source.IsSoftDeleted() {
		return 0, err
	}
	if tags, err := orgSvc.db.GetBookTags(sourceID); err != nil || policy.EvaluatePolicy(tags).NoOrganize {
		return 0, err
	}
	rows, err := orgSvc.db.GetBookFiles(sourceID)
	if err != nil {
		return 0, err
	}
	libraryCopy, err := orgSvc.libraryCopyMadeFrom(source, rows, root)
	if err != nil || libraryCopy == nil || libraryCopy.CreatedAt == nil {
		return 0, err
	}
	madeAt := *libraryCopy.CreatedAt
	have, err := orgSvc.db.GetBookFiles(libraryCopy.ID)
	if err != nil {
		return 0, err
	}

	var late []database.BookFile
	early := 0
	for _, r := range rows {
		switch {
		case r.Missing || r.FilePath == "":
			return 0, nil // the original has lost files: not a book that only grew
		case r.CreatedAt.After(madeAt):
			late = append(late, r)
		default:
			early++
		}
	}
	if len(late) == 0 || len(lateRows(late)) != len(late) {
		return 0, nil
	}
	hashes := map[string]bool{}
	for _, r := range have {
		hashes[r.FileHash], hashes[r.OriginalFileHash] = true, true
	}
	delete(hashes, "")
	if !slices.ContainsFunc(late, func(r database.BookFile) bool { return !hashes[r.FileHash] }) {
		return 0, nil // added by an earlier run
	}
	if early != len(have) {
		return 0, fmt.Errorf("the copy %s has %d files, but was made from %d", libraryCopy.ID, len(have), early)
	}
	places := map[[2]int]bool{}
	for _, r := range have {
		if r.Missing {
			return 0, fmt.Errorf("the copy %s lacks a file on disk", libraryCopy.ID)
		}
		places[[2]int{r.DiscNumber, r.TrackNumber}] = true
	}
	for _, r := range late {
		place := [2]int{r.DiscNumber, r.TrackNumber}
		if r.TrackNumber <= 0 || places[place] {
			return 0, fmt.Errorf("disc %d track %d is already in the copy %s, or no number at all", r.DiscNumber, r.TrackNumber, libraryCopy.ID)
		}
		places[place] = true
		if hashes[r.FileHash] {
			return 0, fmt.Errorf("%s is already in the copy %s", filepath.Base(r.FilePath), libraryCopy.ID)
		}
	}

	org := orgSvc.newOrganizer()
	paths, err := lateFilePaths(org, libraryCopy, rows, have, late)
	if err != nil {
		return 0, err
	}
	plan, err := PlanCloneFiles(late, paths, root)
	if err != nil {
		return 0, err
	}
	for i, f := range plan {
		if f.Destination != filepath.Clean(paths[i]) {
			return 0, fmt.Errorf("%s is taken by another file", paths[i])
		}
		if !f.Adopted {
			continue
		}
		// The same audio with no record is what a run that died between the
		// copy and the write below leaves. With a record it is some book's.
		owners, err := orgSvc.db.BookFilesAtPath(f.Destination)
		if err != nil {
			return 0, err
		}
		if len(owners) > 0 {
			return 0, fmt.Errorf("%s already belongs to %s", f.Destination, owners[0].BookID)
		}
	}
	landing, err := LandCloneFiles(plan, func(src, dst string) error {
		_, err := org.organizeFile(src, dst)
		return err
	}, log)
	if err != nil {
		return 0, err
	}

	newRows := make([]*database.BookFile, len(plan))
	all := slices.Clone(have)
	for i, f := range plan {
		r := f.Source
		r.ID, r.BookID, r.FilePath = ulid.Make().String(), libraryCopy.ID, f.Destination
		r.ITunesPath, r.ITunesPersistentID = "", ""
		r.CreatedAt, r.UpdatedAt = time.Time{}, time.Time{}
		newRows[i] = &r
		all = append(all, r)
	}
	if err := orgSvc.db.BatchCreateBookFiles(newRows); err != nil && !errors.Is(err, database.ErrBookFileDurabilityUnknown) {
		unlinkCreated(landing.Created, root, "")
		return 0, fmt.Errorf("record the added files: %w", err)
	}
	database.SortBookFilesForPlay(all)
	landed := make([]string, len(all))
	for i, r := range all {
		landed[i] = r.FilePath
	}
	if path := BookPathForFiles(orgSvc.db, libraryCopy.ID, landed, all); len(have) == 1 && path != libraryCopy.FilePath {
		// A one-file copy sat at its file; with several it is a folder book.
		if err := orgSvc.modifyBook(libraryCopy.ID, func(b *database.Book) error { b.FilePath = path; return nil }); err != nil {
			log.Warn("Organize: path of %s not updated after adding files: %v", libraryCopy.ID, err)
		}
	}
	if err := orgSvc.db.MarkNeedsRescan(libraryCopy.ID); err != nil {
		log.Warn("Organize: %s not marked for a rescan after adding files: %v", libraryCopy.ID, err)
	}
	return len(plan), nil
}

// libraryCopyMadeFrom is the live organized book in the library that organize
// made from source, or nil: a member of its version group whose path history
// says it came from source's path or one of its files. Another edition in the
// group is not it.
func (orgSvc *Service) libraryCopyMadeFrom(source *database.Book, rows []database.BookFile, root string) (*database.Book, error) {
	history, ok := database.AsCapability[PathHistoryReader](orgSvc.db)
	if !ok || source.VersionGroupID == nil || *source.VersionGroupID == "" {
		return nil, nil
	}
	from := map[string]bool{source.FilePath: true}
	for _, r := range rows {
		from[r.FilePath], from[filepath.Dir(r.FilePath)] = true, true
	}
	members, err := orgSvc.db.GetBooksByVersionGroup(*source.VersionGroupID)
	if err != nil {
		return nil, err
	}
	var found *database.Book
	for i := range members {
		m := &members[i]
		if m.ID == source.ID || m.IsSoftDeleted() || (m.MergedIntoBookID != nil && *m.MergedIntoBookID != "") ||
			m.LibraryState == nil || *m.LibraryState != "organized" || !bookIsInLibrary(m, root) {
			continue
		}
		changes, err := history.GetBookPathHistory(m.ID)
		if err != nil {
			return nil, err
		}
		if !slices.ContainsFunc(changes, func(c database.BookPathChange) bool { return c.ChangeType == "organize" && from[c.OldPath] }) {
			continue
		}
		if found != nil {
			return nil, fmt.Errorf("the book has two library copies, %s and %s", found.ID, m.ID)
		}
		found = m
	}
	return found, nil
}

// lateFilePaths names the late files as organizing the whole book (rows) in one
// go would have, in the folder the copy's own files are in. The files already
// there keep their names.
func lateFilePaths(org *Organizer, libraryCopy *database.Book, rows, have, late []database.BookFile) ([]string, error) {
	entries, err := org.ComputeTargetPaths(libraryCopy, rows)
	if err != nil {
		return nil, err
	}
	target := make(map[string]string, len(entries))
	for _, e := range entries {
		target[e.SourcePath] = e.TargetPath
	}
	dir := filepath.Dir(have[0].FilePath)
	oneFolder := !slices.ContainsFunc(have, func(r database.BookFile) bool { return filepath.Dir(r.FilePath) != dir })
	paths := make([]string, len(late))
	for i, r := range late {
		p := target[r.FilePath]
		if p == "" {
			return nil, fmt.Errorf("no name planned for %s", filepath.Base(r.FilePath))
		}
		if oneFolder {
			p = filepath.Join(dir, filepath.Base(p))
		}
		paths[i] = p
	}
	return paths, nil
}
