// file: internal/organizer/late_files.go
// guid: 70bd2a01-a780-4bea-baab-164f7f2ffc0d

package organizer

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/falkcorp/audiobook-organizer/internal/bookfileaudio"
	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/chaptersource"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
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
			n, err := orgSvc.addLateFilesToCopy(ctx, b.ID, root, false, log)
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

// lateFilesPlan is what bringing late files into a library copy does.
type lateFilesPlan struct {
	copy *database.Book
	// have are the copy's rows and late the original's rows the copy lacks,
	// each in play order. paths are where the late files go.
	have, late []database.BookFile
	paths      []string
	// changed are the rows of have that get another number or name. moves are
	// the renames, in an order in which each name is free by the time it is
	// needed.
	changed []database.BookFile
	moves   []*pathMove
	// timeline maps the times of the copy as it is to those of the full book.
	timeline merge.Timeline
}

// addLateFilesToCopy is addLateFiles for one book, which the caller holds. It
// adds nothing unless the library copy is still exactly what was made from the
// files the book had then: a copy that was joined, trimmed or renumbered since
// is somebody's repair, and files taken off it must not come back. Nor does it
// add audio the copy has already (checkLateAudioIsNew).
//
// Late files can play before the copy's own ("CD 1" after "CD 2"). The copy's
// files are then renamed and renumbered to the places they have in the whole
// book, and listening positions, bookmarks and chapters move with them.
func (orgSvc *Service) addLateFilesToCopy(ctx context.Context, sourceID, root string, anyAge bool, log logger.Logger) (int, error) {
	p, err := orgSvc.planLateFiles(sourceID, root, anyAge)
	if err != nil || p == nil {
		return 0, err
	}
	if !anyAge { // the reviewed repair has just checked it (AddLateFiles)
		if err := checkLateAudioIsNew(ctx, p.have, p.late); err != nil {
			return 0, err
		}
	}
	unlock := lockInPlaceDestinations(p.paths...)
	defer unlock()

	// A name is only free once the copy's own files have moved, so what can be
	// checked before that is.
	own := map[string]bool{}
	for _, r := range p.have {
		own[r.FilePath] = true
	}
	for _, m := range p.moves {
		if _, err := os.Lstat(m.To); (err == nil && !own[m.To]) || (err != nil && !errors.Is(err, fs.ErrNotExist)) {
			return 0, fmt.Errorf("%s is taken by another file", m.To)
		}
		if err := orgSvc.refuseRowsAtDestination(p.copy, m.From, m.To); err != nil {
			return 0, err
		}
	}
	var free []database.BookFile
	var freePaths []string
	for i, path := range p.paths {
		if !own[path] {
			free, freePaths = append(free, p.late[i]), append(freePaths, path)
		}
	}
	if len(free) > 0 {
		if _, err := orgSvc.planLateLanding(free, freePaths, root); err != nil {
			return 0, err
		}
	}

	written, err := orgSvc.makeRoomForLateFiles(p, log)
	if err != nil {
		return 0, err
	}
	undo := func(cause error) error {
		if len(written) == 0 && len(p.moves) == 0 {
			return cause
		}
		return orgSvc.undoMultiFileMove(p.copy, p.moves, written, cause, log)
	}
	plan, err := orgSvc.planLateLanding(p.late, p.paths, root)
	if err != nil {
		return 0, undo(err)
	}
	org := orgSvc.newOrganizer()
	landing, err := LandCloneFiles(plan, func(src, dst string) error {
		_, err := org.organizeFile(src, dst)
		return err
	}, log)
	if err != nil {
		return 0, undo(err)
	}

	newRows := make([]*database.BookFile, len(plan))
	for i, f := range plan {
		r := f.Source
		r.ID, r.BookID, r.FilePath = ulid.Make().String(), p.copy.ID, f.Destination
		r.ITunesPath, r.ITunesPersistentID = "", ""
		r.CreatedAt, r.UpdatedAt = time.Time{}, time.Time{}
		newRows[i] = &r
	}
	if err := orgSvc.db.BatchCreateBookFiles(newRows); err != nil && !errors.Is(err, database.ErrBookFileDurabilityUnknown) {
		unlinkCreated(landing.Created, root, "")
		return 0, undo(fmt.Errorf("record the added files: %w", err))
	}
	orgSvc.finishLateFiles(p, newRows, log)
	return len(plan), nil
}

// planLateFiles decides what addLateFilesToCopy does with one book. nil means
// there is nothing to add; an error says why late files are left out. It
// writes nothing. Files older than lateFileWindow are only considered with
// anyAge.
func (orgSvc *Service) planLateFiles(sourceID, root string, anyAge bool) (*lateFilesPlan, error) {
	source, err := orgSvc.db.GetBookByID(sourceID)
	if err != nil || source == nil || source.IsSoftDeleted() {
		return nil, err
	}
	if tags, err := orgSvc.db.GetBookTags(sourceID); err != nil || policy.EvaluatePolicy(tags).NoOrganize {
		return nil, err
	}
	rows, err := orgSvc.db.GetBookFiles(sourceID)
	if err != nil {
		return nil, err
	}
	libraryCopy, err := orgSvc.libraryCopyMadeFrom(source, rows, root, anyAge)
	if err != nil || libraryCopy == nil || libraryCopy.CreatedAt == nil {
		return nil, err
	}
	have, err := orgSvc.db.GetBookFiles(libraryCopy.ID)
	if err != nil {
		return nil, err
	}

	var early, late []database.BookFile
	for _, r := range rows {
		switch {
		case r.Missing || r.FilePath == "":
			return nil, nil // the original has lost files: not a book that only grew
		case r.CreatedAt.After(*libraryCopy.CreatedAt):
			late = append(late, r)
		default:
			early = append(early, r)
		}
	}
	if len(late) == 0 || (!anyAge && len(lateRows(late)) != len(late)) {
		return nil, nil
	}
	hashes := map[string]bool{}
	for _, r := range have {
		hashes[r.FileHash], hashes[r.OriginalFileHash] = true, true
	}
	delete(hashes, "")
	if !slices.ContainsFunc(late, func(r database.BookFile) bool { return !hashes[r.FileHash] }) {
		return nil, nil // added by an earlier run
	}
	if len(early) != len(have) || len(have) == 0 {
		return nil, fmt.Errorf("the copy %s has %d files, but was made from %d", libraryCopy.ID, len(have), len(early))
	}
	for _, r := range have {
		if _, err := os.Stat(r.FilePath); r.Missing || err != nil {
			return nil, fmt.Errorf("the copy %s lacks a file on disk", libraryCopy.ID)
		}
	}
	for _, r := range late {
		if hashes[r.FileHash] {
			return nil, fmt.Errorf("%s is already in the copy %s", filepath.Base(r.FilePath), libraryCopy.ID)
		}
	}
	for _, list := range [][]database.BookFile{early, late, have} {
		database.SortBookFilesForPlay(list)
	}
	if anyAge {
		// The pass after a scan has its own audio check and measures there. What
		// is measured here is stored with the rows this writes.
		for _, list := range [][]database.BookFile{late, have} {
			for i := range list {
				bookfileaudio.EnsureDuration(&list[i], bookfileaudio.Known{}, nil)
			}
		}
	}
	p := &lateFilesPlan{copy: libraryCopy, have: have, late: late}
	next := slices.Clone(have)
	if err := numberForLateFiles(libraryCopy.ID, early, late, next); err != nil {
		return nil, err
	}
	if err := p.name(orgSvc.newOrganizer(), rows, early, next); err != nil {
		return nil, err
	}
	for i := range next {
		if next[i].FilePath != have[i].FilePath {
			if err := refuseProtectedInPlaceSource(have[i].FilePath, next[i].FilePath); err != nil {
				return nil, err
			}
			p.moves = append(p.moves, &pathMove{From: have[i].FilePath, To: next[i].FilePath, rowIDs: []string{have[i].ID}})
		}
		if next[i].FilePath != have[i].FilePath || next[i].TrackNumber != have[i].TrackNumber || next[i].DiscNumber != have[i].DiscNumber {
			p.changed = append(p.changed, next[i])
		}
	}
	slices.Reverse(p.moves) // every file moves to a later name
	for _, m := range p.moves {
		if err := orgSvc.refuseFilesOwnedElsewhere(libraryCopy, []string{m.From}, m.From, m.To); err != nil {
			return nil, err
		}
	}
	after := slices.Clone(next)
	for i, r := range late {
		r.FilePath = p.paths[i]
		after = append(after, r)
	}
	var known bool
	if p.timeline, known = merge.NewTimeline(have, after); p.timeline.Moved() {
		mover, ok := database.AsCapability[merge.UserProgressMerger](orgSvc.db)
		if !ok {
			return nil, errors.New("a late file plays before others, and this run cannot move listening positions")
		}
		if known {
			return p, nil
		}
		if timed, err := orgSvc.hasTimes(mover, libraryCopy.ID); err != nil {
			return nil, err
		} else if timed {
			return nil, errors.New("a late file plays before others, and the length of a file is not known, so listening positions and chapters could not be moved along")
		}
	}
	return p, nil
}

// hasTimes reports whether anything is stored about times in the book: a
// listening position, a bookmark or chapters of its own.
func (orgSvc *Service) hasTimes(reader merge.UserStateReader, bookID string) (bool, error) {
	if store, ok := database.AsCapability[chapterCarrier](orgSvc.db); ok {
		chapters, err := store.GetChaptersForBook(bookID)
		if err != nil {
			return false, err
		}
		if len(chapters) > 0 && database.ChapterSetSource(chapters) != chaptersource.Synthesized {
			return true, nil
		}
	}
	return merge.BookHasCarryableUserState(reader, bookID)
}

// numberForLateFiles gives the copy's rows (next) the disc and track numbers
// that leave the late files their places. The original's rows have them: the
// scan numbered the whole book. early are the original's rows the copy was
// made from. All lists are in play order.
func numberForLateFiles(copyID string, early, late, next []database.BookFile) error {
	type place struct{ disc, track int }
	at := func(r database.BookFile) place { return place{r.DiscNumber, r.TrackNumber} }
	clash := func(rows []database.BookFile) *database.BookFile {
		taken := map[place]bool{}
		for _, r := range rows {
			taken[at(r)] = true
		}
		for i, r := range late {
			if r.TrackNumber <= 0 || taken[at(r)] {
				return &late[i]
			}
			taken[at(r)] = true
		}
		return nil
	}
	hit := clash(next)
	if hit == nil {
		return nil
	}
	refuse := fmt.Errorf("disc %d track %d is already in the copy %s, or no number at all", hit.DiscNumber, hit.TrackNumber, copyID)
	if clash(early) != nil || !sameFilesInOrder(early, next) {
		return refuse
	}
	for i, r := range next {
		// Any other number was given to the copy by somebody.
		if at(r) != (place{0, i + 1}) {
			return refuse
		}
	}
	for i := range next {
		next[i].DiscNumber, next[i].TrackNumber = early[i].DiscNumber, early[i].TrackNumber
	}
	return nil
}

// sameFilesInOrder reports whether the copy's rows are the original's, one for
// one: the same audio, or the same file name where a tag write changed it.
func sameFilesInOrder(original, libraryCopy []database.BookFile) bool {
	return slices.EqualFunc(original, libraryCopy, func(o, c database.BookFile) bool {
		for _, h := range []string{o.FileHash, o.OriginalFileHash} {
			if h != "" && (h == c.FileHash || h == c.OriginalFileHash) {
				return true
			}
		}
		return o.OriginalFilename != "" && o.OriginalFilename == c.OriginalFilename
	})
}

// name names the late files as organizing the whole book (rows) in one go would
// have, in the folder the copy's own files are in. The files already there
// (next, paired with early) keep their names unless a late file needs one.
func (p *lateFilesPlan) name(org *Organizer, rows, early, next []database.BookFile) error {
	entries, err := org.ComputeTargetPaths(p.copy, rows)
	if err != nil {
		return err
	}
	target := make(map[string]string, len(entries))
	for _, e := range entries {
		target[e.SourcePath] = e.TargetPath
	}
	dir := filepath.Dir(next[0].FilePath)
	oneFolder := !slices.ContainsFunc(next, func(r database.BookFile) bool { return filepath.Dir(r.FilePath) != dir })
	planned := func(r database.BookFile) (string, error) {
		path := target[r.FilePath]
		if path == "" {
			return "", fmt.Errorf("no name planned for %s", filepath.Base(r.FilePath))
		}
		if oneFolder {
			path = filepath.Join(dir, filepath.Base(path))
		}
		return filepath.Clean(path), nil
	}
	used := map[string]bool{}
	for _, r := range next {
		used[r.FilePath] = true
	}
	taken := ""
	for _, r := range p.late {
		path, err := planned(r)
		if err != nil {
			return err
		}
		if used[path] {
			taken = path
		}
		p.paths = append(p.paths, path)
	}
	if taken == "" {
		return nil
	}
	if !oneFolder || !sameFilesInOrder(early, next) {
		return fmt.Errorf("%s is a file of the copy already", taken)
	}
	all := slices.Clone(p.paths)
	for i := range next {
		if next[i].FilePath, err = planned(early[i]); err != nil {
			return err
		}
		all = append(all, next[i].FilePath)
	}
	slices.Sort(all)
	if len(slices.Compact(all)) != len(next)+len(p.late) {
		return errors.New("two files of the whole book would get one name")
	}
	return nil
}

// planLateLanding fixes where the late files land. Each gets exactly its own
// path or the whole book is refused.
func (orgSvc *Service) planLateLanding(late []database.BookFile, paths []string, root string) ([]CloneFile, error) {
	plan, err := PlanCloneFiles(late, paths, root)
	if err != nil {
		return nil, err
	}
	for i, f := range plan {
		if f.Destination != filepath.Clean(paths[i]) {
			return nil, fmt.Errorf("%s is taken by another file", paths[i])
		}
		if !f.Adopted {
			continue
		}
		// The same audio with no record is what a run that died between the
		// copy and the write of its row leaves. With a record it is some book's.
		owners, err := orgSvc.db.BookFilesAtPath(f.Destination)
		if err != nil {
			return nil, err
		}
		if len(owners) > 0 {
			return nil, fmt.Errorf("%s already belongs to %s", f.Destination, owners[0].BookID)
		}
	}
	return plan, nil
}

// makeRoomForLateFiles renames and renumbers the copy's own files, and returns
// each changed row as it was. A failure puts everything back.
func (orgSvc *Service) makeRoomForLateFiles(p *lateFilesPlan, log logger.Logger) ([]database.BookFile, error) {
	for i, m := range p.moves {
		if err := multiFileMove(m.From, m.To); err != nil {
			return nil, orgSvc.undoMultiFileMove(p.copy, p.moves[:i], nil, fmt.Errorf("cannot move %s to %s: %w", m.From, m.To, err), log)
		}
	}
	before := make(map[string]database.BookFile, len(p.have))
	for _, r := range p.have {
		before[r.ID] = r
	}
	var written []database.BookFile
	for _, r := range p.changed {
		if err := orgSvc.db.UpdateBookFile(r.ID, &r); err != nil {
			return nil, orgSvc.undoMultiFileMove(p.copy, p.moves, written, fmt.Errorf("cannot update book_file %s: %w", r.ID, err), log)
		}
		written = append(written, before[r.ID])
	}
	return written, nil
}

// finishLateFiles brings what hangs off the copy's files in line with them. The
// files and rows are in place, so a failure is logged and stops nothing.
func (orgSvc *Service) finishLateFiles(p *lateFilesPlan, newRows []*database.BookFile, log logger.Logger) {
	id := p.copy.ID
	for _, m := range slices.Backward(p.moves) {
		if err := orgSvc.db.RecordPathChange(&database.BookPathChange{BookID: id, OldPath: m.From, NewPath: m.To, ChangeType: "rename"}); err != nil {
			log.Warn("Organize: rename of %s not recorded in the history of %s: %v", m.From, id, err)
		}
	}
	all := slices.Clone(p.have)
	for i := range all {
		if j := slices.IndexFunc(p.changed, func(r database.BookFile) bool { return r.ID == all[i].ID }); j >= 0 {
			all[i] = p.changed[j]
		}
	}
	for _, r := range newRows {
		all = append(all, *r)
	}
	database.SortBookFilesForPlay(all)
	landed := make([]string, len(all))
	for i, r := range all {
		landed[i] = r.FilePath
	}
	// A one-file copy sat at its file; with several it is a folder book. A copy
	// in a shared folder sits at its first file, which may have moved.
	if _, statErr := os.Stat(p.copy.FilePath); len(p.have) == 1 || statErr != nil {
		if path := BookPathForFiles(orgSvc.db, id, landed, all); path != p.copy.FilePath {
			if err := orgSvc.modifyBook(id, func(b *database.Book) error { b.FilePath = path; return nil }); err != nil {
				log.Warn("Organize: path of %s not updated after adding files: %v", id, err)
			}
		}
	}
	orgSvc.addLateChapters(p, newRows, all, log)
	if p.timeline.Moved() {
		if um, ok := database.AsCapability[merge.UserProgressMerger](orgSvc.db); !ok {
			log.Warn("Organize: store cannot move the listening positions of %s after files were added in front", id)
		} else if err := merge.MoveTimeline(um, id, p.timeline); err != nil {
			log.Warn("Organize: listening positions of %s not all moved after files were added in front: %v", id, err)
		}
	}
	if err := orgSvc.db.MarkNeedsRescan(id); err != nil {
		log.Warn("Organize: %s not marked for a rescan after adding files: %v", id, err)
	}
}

// addLateChapters moves the copy's stored chapters to their new times and adds
// one for each late file. A set with one chapter per file is dropped instead:
// readers build that one from the rows.
func (orgSvc *Service) addLateChapters(p *lateFilesPlan, newRows []*database.BookFile, all []database.BookFile, log logger.Logger) {
	store, ok := database.AsCapability[chapterCarrier](orgSvc.db)
	if !ok {
		return
	}
	stored, err := store.GetChaptersForBook(p.copy.ID)
	if err != nil {
		log.Warn("Organize: chapters of %s not updated after adding files: %v", p.copy.ID, err)
		return
	}
	if len(stored) == 0 {
		return
	}
	var chapters []database.Chapter
	if database.ChapterSetSource(stored) != chaptersource.Synthesized {
		chapters = database.LegacyChapterCopy(stored)
		for i := range chapters {
			chapters[i].StartSec, chapters[i].EndSec = p.timeline.At(chapters[i].StartSec), p.timeline.End(chapters[i].EndSec)
		}
		start := 0.0
		for _, r := range all {
			sec, _ := r.DurationSec()
			end := start + float64(sec)
			if sec > 0 && slices.ContainsFunc(newRows, func(n *database.BookFile) bool { return n.ID == r.ID }) {
				title := r.Title
				if title == "" {
					title = strings.TrimSuffix(filepath.Base(r.FilePath), filepath.Ext(r.FilePath))
				}
				chapters = append(chapters, database.Chapter{StartSec: start, EndSec: end, Title: title, Source: chapters[0].Source})
			}
			start = end
		}
		slices.SortStableFunc(chapters, func(a, b database.Chapter) int { return cmp.Compare(a.StartSec, b.StartSec) })
		for i := range chapters {
			chapters[i].ID = i
		}
	}
	if err := store.SaveChaptersForBook(p.copy.ID, chapters); err != nil {
		log.Warn("Organize: chapters of %s not updated after adding files: %v", p.copy.ID, err)
	}
}

// libraryCopyMadeFrom is the live organized book in the library that organize
// made from source, or nil: a member of its version group whose path history
// says it came from source's path or one of its files. Another edition in the
// group is not it.
func (orgSvc *Service) libraryCopyMadeFrom(source *database.Book, rows []database.BookFile, root string, reviewed bool) (*database.Book, error) {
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
	var found []*database.Book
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
		found = append(found, m)
	}
	switch {
	case len(found) == 0:
		return nil, nil
	case len(found) == 1:
		return found[0], nil
	case !reviewed:
		return nil, fmt.Errorf("the book has two library copies, %s and %s", found[0].ID, found[1].ID)
	}
	return orgSvc.copyToComplete(found, len(rows))
}

// copyToComplete picks which of a book's library copies the reviewed repair
// completes: the primary one. nil means one of them already has as many files
// as the original, so the book is there in full and which copy to keep is a
// question for the duplicate repairs.
func (orgSvc *Service) copyToComplete(copies []*database.Book, want int) (*database.Book, error) {
	var primary []*database.Book
	for _, c := range copies {
		files, err := orgSvc.db.GetBookFiles(c.ID)
		if err != nil {
			return nil, err
		}
		present := 0
		for _, f := range files {
			if !f.Missing {
				present++
			}
		}
		if present >= want {
			return nil, nil
		}
		if c.IsPrimaryVersion != nil && *c.IsPrimaryVersion {
			primary = append(primary, c)
		}
	}
	if len(primary) != 1 {
		return nil, fmt.Errorf("the book has %d library copies and %d of them are the primary one", len(copies), len(primary))
	}
	return primary[0], nil
}
