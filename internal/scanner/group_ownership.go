// file: internal/scanner/group_ownership.go
// version: 1.0.0
// guid: 2d749ed0-ec97-4cc8-ba85-4ab901c90ce9
// last-edited: 2026-12-03

package scanner

import (
	"context"
	"path/filepath"
	"slices"
	"strings"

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
// the 2026-12-02 rules (#5175) group folders that earlier scans imported one
// book per file, or as an album book beside per-file books. The save refuses
// such a group (checkFileOwnership: "files are owned by several books") and,
// rightly, then runs nothing for it: no book_file rows, no chapters, no
// scan-cache stamp. But nothing ran for the books that DO own the files
// either. Once one of them was flagged needs_rescan (organize flags the
// source, force-rescan flags the book), every scan rebuilt the same group,
// was refused again, and never cleared the flag or read a changed tag.
//
// THE FIX. Such a group is replaced, before any save, by one book per
// existing owner: the owner's files (a single-file book, or a multi-file book
// keeping the group's FilePath when the owner holds it). Each of those books
// takes the ordinary path, its own lock, read, stamp and flag clear. Nothing
// is merged, no row is moved or deleted and no library state changes here;
// the folder is logged as a candidate for the fragment-consolidation repair,
// which is what merges split books.
//
// A file no one book owns (no row, a contested one, or only a retired row's
// claim) becomes a single-file book only when a book already sits at its path
// (the rowless book a group laid over): that book is then read as itself, and
// gets its row. Any other such file is left out and counted ("unimported"),
// exactly as it was while the group was refused: minting it now would add one
// more single-file book to the split the repair is undoing. It is imported
// once the folder has one owner again, as that book's staged arrival
// (checkFileOwnership step 4) -- after the repair merges the owners, or, for
// a rowless book at the first file, on the next scan, once it has its row.
//
// Only segment groups (more than one SegmentFiles entry) are judged: a
// directory-shaped book at its path takes checkFileOwnership's update
// shortcut and is never refused this way. A skip that does not span more
// than one existing unit (part of a larger book, owned files mixed with new
// ones under one owner) keeps the group, as does a split that would rebuild
// the same group or leave nothing. A store error keeps the group too, so the
// save asks again and fails closed, rather than splitting a genuinely new
// folder into one book per file.
func deferGroupsToOwnership(ctx context.Context, books []Book) []Book {
	store := getStore()
	if store == nil {
		return books
	}
	out := make([]Book, 0, len(books))
	for i := range books {
		b := &books[i]
		if len(b.SegmentFiles) <= 1 || ctx.Err() != nil {
			out = append(out, *b)
			continue
		}
		v, err := checkFileOwnership(b)
		if err != nil || !v.skip || v.regroup == nil {
			out = append(out, *b)
			continue
		}
		parts, unimported, err := splitGroupByOwner(b, v.regroup, func(f string) (bool, error) {
			at, err := store.GetBookByFilePath(f)
			return at != nil, err
		})
		if err != nil || len(parts) == 0 || (len(parts) == 1 && sameFiles(parts[0], b)) {
			out = append(out, *b)
			continue
		}
		noteDeferredGroup(ctx, b, v, len(parts), unimported)
		out = append(out, parts...)
	}
	return out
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
// group. A file whose owner is "" is a single-file book when bookAt says a
// book sits at its path, and is otherwise left out and counted in unimported.
// A bookAt error is returned and the caller keeps the group.
//
// An owner with several files becomes a multi-file book shaped as the album
// grouping makes one: FilePath is the group's FilePath when the owner holds
// that file (the book's lookup key on the scan that imported it), otherwise
// its first file in natural order, and SegmentFiles in natural order. It
// keeps the group's sharesDirectory and chapterSequence.
func splitGroupByOwner(group *Book, owner map[string]string, bookAt func(path string) (bool, error)) (parts []Book, unimported int, err error) {
	single := func(f string) Book {
		return Book{FilePath: f, Format: strings.ToLower(filepath.Ext(f))}
	}
	byOwner := map[string][]string{}
	var order []string // owner ids, and "\x00" + path for an ownerless file with a book at it
	for _, f := range group.SegmentFiles {
		id := owner[f]
		if id == "" {
			at, err := bookAt(f)
			if err != nil {
				return nil, 0, err
			}
			if at {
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
		first := segs[0]
		if slices.Contains(segs, group.FilePath) {
			first = group.FilePath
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

// noteDeferredGroup counts a deferred group on the walk's counters and lists
// the first MaxFileFailureSamples of them at Info: the folder, its files, the
// books it went back to, the files left unimported (no one book owns them and
// no book sits at them) and the owners' ids (a sample), which the
// fragment-consolidation fixer takes as book_ids. These folders recur on
// every scan until the repair merges them, so the rest go to Debug and the
// walk summary carries the total.
func noteDeferredGroup(ctx context.Context, group *Book, v fileOwnershipVerdict, parts, unimported int) {
	rc := scanRunCountersFrom(ctx)
	n := rc.groupsDeferred.Add(1)
	rc.groupsDeferredFiles.Add(int64(len(group.SegmentFiles)))
	rc.groupsDeferredUnimported.Add(int64(unimported))
	ids := v.owners
	if len(ids) > deferredGroupOwnerSample {
		ids = ids[:deferredGroupOwnerSample]
	}
	args := []any{
		"dir", filepath.Dir(group.FilePath),
		"files", len(group.SegmentFiles),
		"books", parts,
		"unimported", unimported,
		"owners", len(v.owners),
		"owner_ids", strings.Join(ids, ","),
		"reason", v.reason,
	}
	if n <= MaxFileFailureSamples {
		logger.InfoCtx(ctx, "scanner grouping not applied: its files already belong to separate books; each is scanned on its own (fragment-consolidation repair candidate)", args...)
		return
	}
	logger.DebugCtx(ctx, "scanner grouping not applied: its files already belong to separate books", args...)
}
