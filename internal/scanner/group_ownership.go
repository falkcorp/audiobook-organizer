// file: internal/scanner/group_ownership.go
// guid: 2d749ed0-ec97-4cc8-ba85-4ab901c90ce9

package scanner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/util"
)

// deferredGroupOwnerSample caps how many owner ids one deferred group's log
// line names. The fragment-consolidation fixer takes them as book_ids.
const deferredGroupOwnerSample = 10

// deferGroupsToOwnership hands back to the existing books every grouped book
// whose files already belong to separate books.
//
// THE FREEZE IT PREVENTS. The grouping rules decide from the files alone, and
// they group folders that earlier scans imported one book per file, or as an
// album book beside per-file books: the 2026-12-02 rules (#5175), and for a
// wholly untagged numbered folder the multi-file detector (AP-5, 2026-06-24).
// The save refuses such a group (checkFileOwnership: "files are owned by
// several books") and, rightly, then runs nothing for it: no book_file rows,
// no chapters, no scan-cache stamp. But nothing ran for the books that DO own
// the files either. Once one of them was flagged needs_rescan (organize flags
// the source, force-rescan flags the book), every scan rebuilt the same group,
// was refused again, and never cleared the flag or read a changed tag.
//
// THE FIX. Such a group is replaced, before any save, by one book per
// existing owner: the owner's files (a single-file book, or a multi-file book
// keeping the owner's own lookup key, splitGroupByOwner). Each of those books
// takes the ordinary path, its own lock, read, stamp and flag clear. Nothing
// is merged and no book_file row is moved or deleted here. A rescan reads and
// writes the owning books the way any scan of them does (an album book whose
// row sits at its folder has it moved to its first file, as an ungrouped album
// rescan does); the folder is logged as a candidate for the
// fragment-consolidation repair, which is what merges split books.
//
// A file no one book owns (no row, a contested one, or only a retired row's
// claim) becomes a single-file book only when no row of any book claims it and
// the book at its path is a live book with no book_file rows at all: the
// rowless book a group was laid over, read as itself so it gets its row.
// A book at that path with rows elsewhere (a stale FilePath), a trashed book
// or a retired shell would be rewritten from a file that is not its own -- its
// hash too, which poisons the hash lookups dedup reads -- so the file is left
// out instead, as is a file with no book at all, and counted ("unimported").
// That is exactly how it was while the group was refused, and minting a book
// for it now would add one more single-file book to the split the repair is
// undoing. It is imported once the folder has one owner, as that book's
// staged arrival (checkFileOwnership step 4).
//
// A part handed back is bound to the book it was handed back to (Book.handBack):
// the walk decides who owns a file, but the save runs later, under the scan
// lock, and may find another book at the file's path (the path index holds one
// book per path, so a book fragment consolidation emptied, or one with a stale
// FilePath, still answers there). It refuses the part then, as an ownership
// skip with no write, instead of reading the file onto that book. The walk
// applies the same rule (handBackTarget.refusal), so a part the save would
// refuse is counted as refused and a split whose every part would be refused
// is not made.
//
// COST. The check runs in the walk, before the worker's skip check, so it is
// gated on the same classification (classifySkipBook against the run's
// scan-cache map, which PerformScan installs before the walk): a group the
// worker would skip as unchanged is kept as it is and costs a stat per file,
// not an ownership read. Only a group with a changed, flagged or never-stamped
// file pays the ownership check, and the worker then reads it anyway. A walk
// with no cache installed (a full or folder scan) checks every multi-file
// group, as its worker re-reads every book.
//
// Only segment groups (more than one SegmentFiles entry) are judged: a
// directory-shaped book at its path takes checkFileOwnership's update
// shortcut and is never refused this way. The group is kept as it is when
// the refusal does not span more than one existing book (part of a larger
// book, owned files mixed with new ones under one owner), when the split
// would rebuild the group or leave nothing, when the save would refuse every
// book the split gives back, and on any store error, so the save asks again
// and fails closed rather than a genuinely new folder being split into one
// book per file. The walk of a scan then asks the owners of a group that was
// kept, or of a part the save would refuse, to be read whole
// (readRefusedAsOwners).
func deferGroupsToOwnership(ctx context.Context, books []Book) []Book {
	store := getStore()
	if store == nil {
		return books
	}
	cache := scanCacheFor(ctx)
	freshCutoff, _ := rescanGateNow(time.Now())

	out := make([]Book, 0, len(books))
	for i := range books {
		b := &books[i]
		if len(b.SegmentFiles) <= 1 || ctx.Err() != nil {
			out = append(out, *b)
			continue
		}
		if skip, _ := classifySkipBook(scanFileSetFor(b), cache, freshCutoff, os.Stat); skip {
			out = append(out, *b) // the worker skips it unread: nothing to hand back
			continue
		}
		parts, d, ok := handBackToOwners(store, b)
		if !ok {
			out = append(out, *b)
			continue
		}
		noteDeferredGroup(ctx, b, d)
		out = append(out, parts...)
	}
	return out
}

// handBackTarget binds a part deferGroupsToOwnership handed back to the one
// existing book the save must resolve for it. The zero value binds nothing.
type handBackTarget struct {
	// bookID is the owner the part was handed back to, or, with rowless, the
	// rowless live book at its file.
	bookID string
	// rowless: bookID is a book with no rows that an ownerless file is read
	// as (rowlessLiveBookAt), not an owner.
	rowless bool
	// whole: the part is bookID with all its files, read from its records
	// (ownerWhole).
	whole bool
}

// refusal says why the save must refuse a part handed back to t.bookID, or ""
// when it may proceed: every book the lookups named for it (at its path, by
// its organizer-ID tag, owning its files) must be that book, one of them must
// exist, and it must not be in the trash. Anything else would write the part's
// hash, tags and rows onto a different book, or mint a book for a file the
// group's refusal had left alone. Trashed owners are refused too: the group is
// refused on main when every owner is trashed, so that a scan does not revive
// what the user deleted.
func (t handBackTarget) refusal(e *scanExisting) string {
	if t.bookID == "" {
		return ""
	}
	var resolved *database.Book
	for _, named := range []*database.Book{e.byPath, e.byOrgID, e.byOwner} {
		if named == nil {
			continue
		}
		if named.ID != t.bookID {
			return fmt.Sprintf("handed back to book %s, but book %s is the one at this file", t.bookID, named.ID)
		}
		resolved = named
	}
	switch {
	case resolved == nil:
		return fmt.Sprintf("handed back to book %s, which owns no row of this file and sits at no path of it", t.bookID)
	case isPutAway(resolved):
		return fmt.Sprintf("handed back to book %s, which is in the trash or merged away", t.bookID)
	}
	return ""
}

// stillHolds re-reads, under the scan lock, what made an ownerless file
// readable as the rowless book t.bookID: the walk decided it, and a book that
// gained a row of another file, or a claim on the file, since is no longer
// rowless. The row of this very file, which the part's own first save gave it
// (createSingleFileBookFile), does not count against it: the inline AI phase
// saves the part again after that. "" when it holds or t is not a rowless
// binding.
func (t handBackTarget) stillHolds(store scannerStore, path string) (string, error) {
	if !t.rowless {
		return "", nil
	}
	at, err := liveBookAtWithRowsOnly(store, path, true)
	if err != nil {
		return "", err
	}
	if at == nil || at.ID != t.bookID {
		return fmt.Sprintf("handed back as the rowless book %s, which no longer qualifies (it gained a row of another file, another claim on the file was made, or it left the path)", t.bookID), nil
	}
	return "", nil
}

// deferredGroup is what handing one group back did, for its log line.
type deferredGroup struct {
	reason     string
	owners     []string // the books handed back their files, sorted
	accepted   int      // books the save will take
	refused    int      // books the save will refuse all the same
	unimported []string // files left out
	byFile     map[string]fileClaims
}

// handBackToOwners splits group by its files' owners when the save would
// refuse it as spanning several existing books, and reports ok=false (keep
// the group) otherwise; see deferGroupsToOwnership.
func handBackToOwners(store scannerStore, group *Book) ([]Book, deferredGroup, bool) {
	var d deferredGroup
	v, err := checkFileOwnership(group)
	if err != nil || !v.skip || v.regroup == nil {
		return nil, d, false
	}
	seen := map[string]bool{}
	for _, id := range v.regroup {
		if id != "" && !seen[id] {
			seen[id] = true
			d.owners = append(d.owners, id)
		}
	}
	slices.Sort(d.owners)
	parts, unimported, err := splitGroupByOwner(group, v.regroup, v.ownerPaths, func(f string) (string, error) {
		at, err := rowlessLiveBookAt(store, f)
		if at == nil || err != nil {
			return "", err
		}
		return at.ID, nil
	})
	if err != nil || len(parts) == 0 || (len(parts) == 1 && sameFiles(parts[0], group)) {
		return nil, d, false
	}
	for i := range parts {
		if handedBackPartRefused(store, &parts[i]) {
			d.refused++
		} else {
			d.accepted++
		}
	}
	if d.accepted == 0 {
		return nil, d, false
	}
	d.reason, d.unimported, d.byFile = v.reason, unimported, v.byFile
	return parts, d, true
}

// refuseHandedBackPart is the save's check of a part handed back to its owner,
// run under the scan lock before the file is hashed and before anything is
// created or written: the book at the part's path, or owning its files, must
// be the book it was handed back to (handBackTarget.refusal), and a rowless
// book it is read as must still qualify (stillHolds). It returns the skip to
// return beside errFileOwnedByOtherBook, an error when a read failed (the save
// fails closed), or nil, nil to carry on. Only the half of the check that
// needs no file tag is here; the organizer-ID half runs after
// lookupScanExisting, which needs the hash.
func refuseHandedBackPart(ctx context.Context, store scannerStore, book *Book, verdict fileOwnershipVerdict) (*ownershipSkip, error) {
	t := book.handBack
	if t.bookID == "" {
		return nil, nil
	}
	refuse := func(why string) (*ownershipSkip, error) {
		return &ownershipSkip{Path: book.FilePath, Owners: []string{t.bookID}, Reason: why}, errFileOwnedByOtherBook
	}
	e := &scanExisting{}
	if err := e.lookupPathAndOwner(store, book.FilePath, verdict.sameBook); err != nil {
		scanRunCountersFrom(ctx).ownershipLookupErr.Add(1)
		return nil, fmt.Errorf("skipping import of %s: file ownership undeterminable: %w", book.FilePath, err)
	}
	if why := t.refusal(e); why != "" {
		return refuse(why)
	}
	why, err := t.stillHolds(store, book.FilePath)
	if err != nil {
		scanRunCountersFrom(ctx).ownershipLookupErr.Add(1)
		return nil, fmt.Errorf("skipping import of %s: file ownership undeterminable: %w", book.FilePath, err)
	}
	if why != "" {
		return refuse(why)
	}
	return nil, nil
}

// handedBackPartRefused reports whether the save would refuse part, a book
// splitGroupByOwner returned: its files' ownership verdict, and then the rule
// of handBackTarget.refusal against the books at its path and owning its files,
// read the way lookupScanExisting reads them. A store error counts as refused
// (the save fails closed on it too).
func handedBackPartRefused(store scannerStore, part *Book) bool {
	v, err := checkFileOwnership(part)
	if err != nil || (v.skip && v.appendTo == "") {
		return true
	}
	e := &scanExisting{}
	if err := e.lookupPathAndOwner(store, part.FilePath, v.sameBook); err != nil {
		return true
	}
	return part.handBack.refusal(e) != ""
}

// rowlessLiveBookAt is the book an ownerless file of a handed-back group may be
// read as, or nil: the book at path when it is live (not trashed, not a
// retired shell) and has no book_file rows at all, and no row of any book --
// live, contested or retired -- claims the file. A file two live books claim,
// or only a retired row does, is refused by the save as it was by the group
// (retiredOnlyVerdict); reading it as the book at its path would mint a live
// row beside those claims. Any other book at the path keeps its row untouched.
//
// It runs at the walk and again in the save, under the scan lock
// (handBackTarget.stillHolds), so a book that gained a row in between is not
// read as itself.
func rowlessLiveBookAt(store scannerStore, path string) (*database.Book, error) {
	return liveBookAtWithRowsOnly(store, path, false)
}

// liveBookAtWithRowsOnly is rowlessLiveBookAt's test, with one allowance when
// ownRow is set: the book may hold the row its own scan of this file minted
// (a live row of that book at path, and nothing else of its own) and no other
// row or claim of any book. The save runs it that way (handBackTarget.stillHolds):
// the inline AI phase saves the same part a second time after the worker gave
// it the book_file row of its file, and the second save must not read that row
// as the book having stopped being the rowless book the part was handed back
// to. A row of the book elsewhere, any other book's claim on the file, or a
// retired claim still fails it.
func liveBookAtWithRowsOnly(store scannerStore, path string, ownRow bool) (*database.Book, error) {
	at, err := store.GetBookByFilePath(path)
	if err != nil || at == nil || isPutAway(at) {
		return nil, err
	}
	rows, err := store.GetBookFiles(at.ID)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		if !ownRow || r.FilePath != path {
			return nil, nil
		}
	}
	claims, err := database.BookFileRowsAtPath(store, path)
	if err != nil {
		return nil, err
	}
	for _, c := range claims {
		if !ownRow || c.BookID != at.ID || c.Retired {
			return nil, nil
		}
	}
	shell, err := isRetiredShell(store, at.ID)
	if err != nil || shell {
		return nil, err
	}
	return at, nil
}

// sameFiles reports whether part claims exactly the group's files.
func sameFiles(part Book, group *Book) bool {
	files := part.SegmentFiles
	if len(files) == 0 {
		files = []string{part.FilePath}
	}
	if len(files) != len(group.SegmentFiles) {
		return false
	}
	for _, f := range files {
		if !slices.Contains(group.SegmentFiles, f) {
			return false
		}
	}
	return true
}

// splitGroupByOwner is the group as the existing books hold it: one book per
// owner in owner[f], in the order the owners' first files appear in the
// group. A file whose owner is "" is a single-file book when readAsItself
// names the book it is read as (a non-empty id), and is otherwise left out and
// named in unimported. A readAsItself error is returned and the caller keeps
// the group. Every book returned carries the id of the book it was handed back
// to (Book.handBack), which the save holds it to.
//
// An owner with several files becomes a multi-file book with SegmentFiles in
// natural order and the group's sharesDirectory and chapterSequence. Its
// FilePath is the lookup key the owner already answers to: its stored
// FilePath (ownerPaths) when that is one of its files, else the group's
// FilePath when the owner holds it, else its first file in byte order -- the
// os.ReadDir order the album grouping takes its first file from. Natural
// order would move a key from "Chapter 10" to "Chapter 2".
func splitGroupByOwner(group *Book, owner, ownerPaths map[string]string, readAsItself func(path string) (string, error)) (parts []Book, unimported []string, err error) {
	single := func(f string, target handBackTarget) Book {
		return Book{FilePath: f, Format: strings.ToLower(filepath.Ext(f)), handBack: target}
	}
	byOwner := map[string][]string{}
	itself := map[string]string{} // ownerless file read as itself -> the book it is
	var order []string            // owner ids, and "\x00" + path for an ownerless file read as itself
	for _, f := range group.SegmentFiles {
		id := owner[f]
		if id == "" {
			bookID, err := readAsItself(f)
			if err != nil {
				return nil, nil, err
			}
			if bookID != "" {
				itself[f] = bookID
				order = append(order, "\x00"+f)
			} else {
				unimported = append(unimported, f)
			}
			continue
		}
		if byOwner[id] == nil {
			order = append(order, id)
		}
		byOwner[id] = append(byOwner[id], f)
	}
	parts = make([]Book, 0, len(order))
	for _, key := range order {
		if f, ok := strings.CutPrefix(key, "\x00"); ok {
			parts = append(parts, single(f, handBackTarget{bookID: itself[f], rowless: true}))
			continue
		}
		files := byOwner[key]
		if len(files) == 1 {
			parts = append(parts, single(files[0], handBackTarget{bookID: key}))
			continue
		}
		segs := slices.Clone(files)
		slices.SortFunc(segs, util.CompareNatural)
		var first string
		switch {
		case slices.Contains(segs, ownerPaths[key]):
			first = ownerPaths[key]
		case slices.Contains(segs, group.FilePath):
			first = group.FilePath
		default:
			first = slices.Min(segs)
		}
		parts = append(parts, Book{
			FilePath:        first,
			Format:          strings.ToLower(filepath.Ext(first)),
			SegmentFiles:    segs,
			sharesDirectory: group.sharesDirectory,
			chapterSequence: group.chapterSequence,
			timeRange:       group.timeRange,
			timeRangeName:   group.timeRangeName,
			handBack:        handBackTarget{bookID: key},
		})
	}
	return parts, unimported, nil
}

// noteDeferredGroup counts a handed-back group on the walk's counters and
// lists the first MaxFileFailureSamples of them at Info: the folder, its
// files, how many books the save will take and refuse, the files left
// unimported, and the ids (a sample) of the books handed back their files,
// which the fragment-consolidation fixer takes as book_ids. These folders
// recur on every scan that re-reads them until the repair merges them, so
// the rest go to Debug and the walk summary carries the total.
func noteDeferredGroup(ctx context.Context, group *Book, d deferredGroup) {
	rc := scanRunCountersFrom(ctx)
	n := rc.groupsDeferred.Add(1)
	rc.groupsDeferredFiles.Add(int64(len(group.SegmentFiles)))
	rc.groupsDeferredUnimported.Add(int64(len(d.unimported)))
	left := make(map[string]fileClaims, len(d.unimported))
	for _, f := range d.unimported {
		left[f] = d.byFile[f]
	}
	noteBesideOwners(ctx, left, nil, d.owners)
	ids := d.owners
	if len(ids) > deferredGroupOwnerSample {
		ids = ids[:deferredGroupOwnerSample]
	}
	args := []any{
		"dir", filepath.Dir(group.FilePath),
		"files", len(group.SegmentFiles),
		"books", d.accepted,
		"refused", d.refused,
		"unimported", len(d.unimported),
		"owners", len(d.owners),
		"owner_ids", strings.Join(ids, ","),
		"reason", d.reason,
	}
	if n <= MaxFileFailureSamples {
		logger.InfoCtx(ctx, "scanner grouping not applied: its files already belong to separate books; the owning books are scanned on their own (fragment-consolidation repair candidate)", args...)
		return
	}
	logger.DebugCtx(ctx, "scanner grouping not applied: its files already belong to separate books", args...)
}
