// file: internal/scanner/group_ownership.go
// version: 1.0.0
// guid: 2d749ed0-ec97-4cc8-ba85-4ab901c90ce9
// last-edited: 2026-12-03

package scanner

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/config"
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
// is merged, no row is moved or deleted and no library state changes here;
// the folder is logged as a candidate for the fragment-consolidation repair,
// which is what merges split books.
//
// A file no one book owns (no row, a contested one, or only a retired row's
// claim) becomes a single-file book only when the book at its path is a live
// book with no book_file rows at all and is not one of the group's owners:
// the rowless book a group was laid over, read as itself so it gets its row.
// A book at that path with rows elsewhere (a stale FilePath), a trashed book
// or a retired shell would be rewritten from a file that is not its own -- its
// hash too, which poisons the hash lookups dedup reads -- so the file is left
// out instead, as is a file with no book at all, and counted ("unimported").
// That is exactly how it was while the group was refused, and minting a book
// for it now would add one more single-file book to the split the repair is
// undoing. It is imported once the folder has one owner, as that book's
// staged arrival (checkFileOwnership step 4).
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
// book per file.
func deferGroupsToOwnership(ctx context.Context, books []Book) []Book {
	store := getStore()
	if store == nil {
		return books
	}
	globalScanCacheMu.RLock()
	cache := globalScanCache
	globalScanCacheMu.RUnlock()
	freshCutoff := rescanFreshCutoff(time.Now(), config.AppConfig.MinRescanAgeHours)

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

// deferredGroup is what handing one group back did, for its log line.
type deferredGroup struct {
	reason     string
	owners     []string // the books handed back their files, sorted
	accepted   int      // books the save will take
	refused    int      // books the save will refuse all the same
	unimported int      // files left out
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
	owners := map[string]bool{}
	for _, id := range v.regroup {
		if id != "" && !owners[id] {
			owners[id] = true
			d.owners = append(d.owners, id)
		}
	}
	slices.Sort(d.owners)
	parts, unimported, err := splitGroupByOwner(group, v.regroup, v.ownerPaths, func(f string) (bool, error) {
		return rowlessLiveBookAt(store, f, owners)
	})
	if err != nil || len(parts) == 0 || (len(parts) == 1 && sameFiles(parts[0], group)) {
		return nil, d, false
	}
	for i := range parts {
		pv, perr := checkFileOwnership(&parts[i])
		if perr != nil || (pv.skip && pv.appendTo == "") {
			d.refused++
		} else {
			d.accepted++
		}
	}
	if d.accepted == 0 {
		return nil, d, false
	}
	d.reason, d.unimported = v.reason, unimported
	return parts, d, true
}

// rowlessLiveBookAt reports whether the book at path is one an ownerless file
// of a handed-back group may be read as: a live book (not trashed, not a
// retired shell) with no book_file rows at all, and not one of the group's
// owners. Any other book at that path keeps its row untouched.
func rowlessLiveBookAt(store scannerStore, path string, owners map[string]bool) (bool, error) {
	at, err := store.GetBookByFilePath(path)
	if err != nil || at == nil || at.IsSoftDeleted() || owners[at.ID] {
		return false, err
	}
	rows, err := store.GetBookFiles(at.ID)
	if err != nil || len(rows) > 0 {
		return false, err
	}
	shell, err := isRetiredShell(store, at.ID)
	return err == nil && !shell, err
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
// says so, and is otherwise left out and counted in unimported. A
// readAsItself error is returned and the caller keeps the group.
//
// An owner with several files becomes a multi-file book with SegmentFiles in
// natural order and the group's sharesDirectory and chapterSequence. Its
// FilePath is the lookup key the owner already answers to: its stored
// FilePath (ownerPaths) when that is one of its files, else the group's
// FilePath when the owner holds it, else its first file in byte order -- the
// os.ReadDir order the album grouping takes its first file from. Natural
// order would move a key from "Chapter 10" to "Chapter 2".
func splitGroupByOwner(group *Book, owner, ownerPaths map[string]string, readAsItself func(path string) (bool, error)) (parts []Book, unimported int, err error) {
	single := func(f string) Book {
		return Book{FilePath: f, Format: strings.ToLower(filepath.Ext(f))}
	}
	byOwner := map[string][]string{}
	var order []string // owner ids, and "\x00" + path for an ownerless file read as itself
	for _, f := range group.SegmentFiles {
		id := owner[f]
		if id == "" {
			ok, err := readAsItself(f)
			if err != nil {
				return nil, 0, err
			}
			if ok {
				order = append(order, "\x00"+f)
			} else {
				unimported++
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
			parts = append(parts, single(f))
			continue
		}
		files := byOwner[key]
		if len(files) == 1 {
			parts = append(parts, single(files[0]))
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
	rc.groupsDeferredUnimported.Add(int64(d.unimported))
	ids := d.owners
	if len(ids) > deferredGroupOwnerSample {
		ids = ids[:deferredGroupOwnerSample]
	}
	args := []any{
		"dir", filepath.Dir(group.FilePath),
		"files", len(group.SegmentFiles),
		"books", d.accepted,
		"refused", d.refused,
		"unimported", d.unimported,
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
