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
// keeping the group's FilePath when the owner holds it), and a single-file
// book for each file no one book owns (unowned, contested, or claimed only by
// a retired row), whose own save then decides exactly as it did before the
// 2026-12-02 rules. Each of those books takes the ordinary path, its own lock,
// read, stamp and flag clear. Nothing is merged, no row is moved or deleted
// and no library state changes here; the folder is logged as a candidate for
// the fragment-consolidation repair, which is what merges split books.
//
// Only segment groups (more than one SegmentFiles entry) are judged: a
// directory-shaped book at its path takes checkFileOwnership's update
// shortcut and is never refused this way. A skip that does not span more
// than one existing unit (part of a larger book, owned files mixed with new
// ones under one owner) keeps the group: splitting it would rebuild the same
// group. A store error keeps the group too, so the save asks again and fails
// closed, rather than splitting a genuinely new folder into one book per file.
func deferGroupsToOwnership(ctx context.Context, books []Book) []Book {
	if getStore() == nil {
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
		parts := splitGroupByOwner(b, v.regroup)
		if len(parts) <= 1 {
			out = append(out, *b)
			continue
		}
		noteDeferredGroup(ctx, b, v, len(parts))
		out = append(out, parts...)
	}
	return out
}

// splitGroupByOwner is the group as the existing books hold it: one book per
// owner in owner[f], in the order the owners' first files appear in the
// group, and a single-file book for each file whose owner is "".
//
// An owner with several files becomes a multi-file book shaped as the album
// grouping makes one: FilePath is the group's FilePath when the owner holds
// that file (the book's lookup key on the scan that imported it), otherwise
// its first file in natural order, and SegmentFiles in natural order. It
// keeps the group's sharesDirectory and chapterSequence.
func splitGroupByOwner(group *Book, owner map[string]string) []Book {
	single := func(f string) Book {
		return Book{FilePath: f, Format: strings.ToLower(filepath.Ext(f))}
	}
	byOwner := map[string][]string{}
	var order []string // owner ids, and "" + path for an ownerless file
	for _, f := range group.SegmentFiles {
		id := owner[f]
		if id == "" {
			order = append(order, "\x00"+f)
			continue
		}
		if byOwner[id] == nil {
			order = append(order, id)
		}
		byOwner[id] = append(byOwner[id], f)
	}
	parts := make([]Book, 0, len(order))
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
	return parts
}

// noteDeferredGroup counts a deferred group on the walk's counters and lists
// the first MaxFileFailureSamples of them at Info: the folder, its files, the
// books it went back to and the owners' ids (a sample), which the
// fragment-consolidation fixer takes as book_ids. These folders recur on
// every scan until the repair merges them, so the rest go to Debug and the
// walk summary carries the total.
func noteDeferredGroup(ctx context.Context, group *Book, v fileOwnershipVerdict, parts int) {
	rc := scanRunCountersFrom(ctx)
	n := rc.groupsDeferred.Add(1)
	rc.groupsDeferredFiles.Add(int64(len(group.SegmentFiles)))
	ids := v.owners
	if len(ids) > deferredGroupOwnerSample {
		ids = ids[:deferredGroupOwnerSample]
	}
	args := []any{
		"dir", filepath.Dir(group.FilePath),
		"files", len(group.SegmentFiles),
		"books", parts,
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
