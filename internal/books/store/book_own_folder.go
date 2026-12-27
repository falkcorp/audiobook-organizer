// file: internal/books/store/book_own_folder.go
// guid: 83d7e159-50f7-47e5-8303-8d8212c3bd8e

package store

import (
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/chaptershape"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"
	"github.com/falkcorp/audiobook-organizer/internal/trackseq"
)

// Copies of a book's files.
//
// WHY this exists: a book's book_file rows can point at several copies of the
// same content — the iTunes copy, the organized library copy, chapter files
// left behind by an older layout, and `_copyN` twins that organize minted
// beside an occupant (nextAvailableTargetPath) inside the book's own folder.
// Every consumer that sums the rows (the ABS mapper, the ABS progress/userdata
// duration, RecomputeBookAggregates, zero_rows_only) then counts that content
// once per copy. Measured 2026-09-25: "Awaken Online: Flame" has `_copy1`
// twins and zero-duration rows all inside its own folder; filling its zero
// rows would have taken it to about 26.4 h against a true 21.85 h.
//
// No existing BookFile field can mark the extra copies out of the sum:
//   - Missing is ignored by the ABS mapper (it sums every row), and
//     ComputeBookRuntime drops a missing row only when it is a content
//     duplicate of a present one. It would also be false: the files exist,
//     and the next rescan's stat flips it back.
//   - SkipScan and VersionID are honoured by neither sum; there is no
//     superseded / role / kind field.
//
// Not every row outside the book's own folder is a copy: a merge moves the
// loser's rows to the winner, and they stay in the loser's folder until
// organize runs. They are real content and must count (the owner's decision
// of 2026-09-25, "skip only copies"; TestMoveBookFilesToBookRecomputesBothBooks
// pins it). And not every `_copyN` name is a copy: organize also suffixes a
// DIFFERENT file that collided with an occupant, so prod has distinct chapters
// named "... - 02_copy1.m4a" with their own sizes. Those must count.
//
// So the rule is evidence, not location: rows that are copies of each other
// (IsBookFileCopy) form one cluster, and exactly one row per cluster counts —
// wherever the rows sit (one folder, own folder vs elsewhere, or two folders
// that are both elsewhere). A row that is a copy of no other row counts. The
// row a cluster counts is chosen by keeperLess. The rows are never deleted or
// rewritten — the copies are simply not summed.
//
// One limit, kept from #3552: rows in DIFFERENT directories are matched only
// when the book has a present row in its own folder (HasOwnBasis). Without
// one, Book.FilePath may be the stale one and the rows may be a merge's moved
// rows from several losers, which the owner's "skip only copies" decision says
// must count; so only same-directory copies (a `_copyN` twin beside its
// original) are found there. That evidence does not depend on which folder is
// the book's.

// OwnFolderSplit partitions a book's rows by the book's own folder (the
// directory of Book.FilePath) and marks the copies.
type OwnFolderSplit struct {
	// Dir is the book's own folder, or "" when Book.FilePath gives none.
	Dir string
	// Own are the rows inside Dir (recursively: CD1/, CD2/ subfolders count),
	// copies included, version-slot rows (Slots) excluded.
	Own []BookFile
	// Copies are the rows excluded from the sums: every row of a copy cluster
	// except its keeper, inside or outside Dir, the parts of a book that is
	// also there as one file (markPartsBesideWhole), and the missing rows of a
	// book whose present rows are all of it (markDeadRows, markDeadTwins).
	Copies []BookFile
	// Others are the rows outside Dir that are not copies. They count.
	Others []BookFile
	// Slots are the rows that live in a version slot, <book folder>/.versions/
	// <version id>/: the files of a trashed or alternate version, which the
	// player does not play. They are in none of Own, Copies and Others, they
	// never take part in the copy clustering, and Counted drops them.
	Slots []BookFile

	// outside is how many rows lie outside Dir, copies included (0 when Dir
	// is "").
	outside int
	// copyIdx are the Copies' indexes in the files slice that was split.
	copyIdx []int
	// slotIdx are the Slots' indexes in the files slice that was split.
	slotIdx []int
}

// HasOutside reports whether any row lies outside the own folder.
func (s OwnFolderSplit) HasOutside() bool {
	return s.outside > 0
}

// HasOwnBasis reports whether at least one own-folder row is present on disk.
// Without one Book.FilePath may be the stale one (book.file_path is known to
// lag the active book_file rows).
func (s OwnFolderSplit) HasOwnBasis() bool {
	for i := range s.Own {
		if !s.Own[i].Missing {
			return true
		}
	}
	return false
}

// Counted returns the rows every sum over this book must use: files without
// the Copies and the Slots, in their original order. With neither it returns
// files unchanged.
func (s OwnFolderSplit) Counted(files []BookFile) []BookFile {
	if len(s.Copies) == 0 && len(s.Slots) == 0 {
		return files
	}
	drop := make(map[int]bool, len(s.copyIdx)+len(s.slotIdx))
	for _, i := range s.copyIdx {
		drop[i] = true
	}
	for _, i := range s.slotIdx {
		drop[i] = true
	}
	out := make([]BookFile, 0, len(files)-len(drop))
	for i := range files {
		if !drop[i] {
			out = append(out, files[i])
		}
	}
	return out
}

// IsVersionSlotFile reports whether f lives in a version slot, the
// .versions/<version id>/ folder where the files of a trashed or alternate
// version are kept (internal/versions moves a version's files there when it
// stops being the active one, and back when it is promoted). Such a file is not
// part of what the book plays, wherever the book's own folder is: either it
// lies under a .versions/ directory below dir, or its path carries the slot of
// the very version its row belongs to. The second test does not depend on dir,
// so a stale or empty Book.FilePath does not make a slot row look like an
// ordinary one. dir may be "".
func IsVersionSlotFile(f BookFile, dir string) bool {
	if pathutil.HasSlotPair(f.FilePath, f.VersionID) {
		return true
	}
	return dir != "" && pathutil.UnderVersionsDir(f.FilePath, dir)
}

// SplitOwnFolderFiles partitions files by the book's own folder and marks the
// copies. It keeps the order of files within each part. book may be nil: the
// copies are still found, there is only no own folder to prefer a keeper in.
//
// Rows in a version slot (IsVersionSlotFile) are set aside first, as Slots:
// they are not the book's own files, they are not outside it either, and they
// are never compared against the other rows, so a slot row can neither be the
// keeper that makes a live row a copy nor be counted itself.
func SplitOwnFolderFiles(book *Book, files []BookFile) OwnFolderSplit {
	var s OwnFolderSplit
	if book != nil {
		s.Dir = BookOwnFolder(book.FilePath, files)
	}
	inside := make([]bool, len(files))
	slot := make([]bool, len(files))
	for i := range files {
		switch {
		case IsVersionSlotFile(files[i], s.Dir):
			slot[i] = true
			s.Slots = append(s.Slots, files[i])
			s.slotIdx = append(s.slotIdx, i)
		case s.Dir == "":
		case pathutil.IsWithin(files[i].FilePath, s.Dir):
			inside[i] = true
			s.Own = append(s.Own, files[i])
		default:
			s.outside++
		}
	}
	isCopy := markBookFileCopies(files, inside, slot, s.HasOwnBasis(), statedRuntimeSec(book))
	markPartsBesideWhole(files, isCopy, slot, statedRuntimeSec(book))
	markDeadRows(files, isCopy, slot, statedRuntimeSec(book))
	markDeadTwins(files, isCopy, slot, statedRuntimeSec(book))
	for i := range files {
		switch {
		case slot[i]:
		case isCopy[i]:
			s.Copies = append(s.Copies, files[i])
			s.copyIdx = append(s.copyIdx, i)
		case s.Dir != "" && !inside[i]:
			s.Others = append(s.Others, files[i])
		}
	}
	return s
}

// OwnFolderFiles is SplitOwnFolderFiles(book, files).Counted(files): the rows
// a book's duration and size sums must count.
func OwnFolderFiles(book *Book, files []BookFile) []BookFile {
	return SplitOwnFolderFiles(book, files).Counted(files)
}

// markBookFileCopies clusters files by IsBookFileCopy and marks every row of a
// cluster except its keeper. Rows are visited in keeper order and a row is a
// copy when it is a copy of a row already kept, so each cluster keeps its best
// row. Candidates come from two buckets (hash; copy-normalized name + size)
// rather than every pair: the ABS item view runs this for every book it
// renders, and some books hold ~1,500 rows. crossDir false restricts matches
// to rows in the same directory, except wholeBookTwins: that limit protects
// rows a merge moved in from another folder, and two files that each last as
// long as the whole book are not two parts of it wherever they lie. Rows with slot[i] set are left out entirely:
// they are neither compared nor marked. wholeSec is the book's stated runtime
// (statedRuntimeSec), 0 when it has none; see wholeBookTwins.
func markBookFileCopies(files []BookFile, inside, slot []bool, crossDir bool, wholeSec int) []bool {
	isCopy := make([]bool, len(files))
	if len(files) < 2 {
		return isCopy
	}
	order := make([]int, 0, len(files))
	// frozen is computed once here, not in the comparator: the sort compares
	// each row O(log n) times and the predicate allocates.
	frozen := make([]bool, len(files))
	for i := range files {
		if slot[i] {
			continue
		}
		order = append(order, i)
		frozen[i] = pathutil.UnderFrozenITunesTree(files[i].FilePath)
	}
	sort.SliceStable(order, func(a, b int) bool {
		return keeperLess(files, inside, frozen, order[a], order[b])
	})

	type nameSize struct {
		name string
		size int64
	}
	byHash := map[string][]int{}
	byName := map[nameSize][]int{}
	// byDirSize buckets the whole-file twin case of IsBookFileCopy, which
	// shares no name: same directory, same size, hour-plus measured duration.
	byDirSize := map[nameSize][]int{}
	dirSizeKey := func(f BookFile) (nameSize, bool) {
		sec, known := f.DurationSec()
		if f.FileSize <= 0 || f.FilePath == "" || !known || sec < wholeFileCopyMinSec {
			return nameSize{}, false
		}
		return nameSize{filepath.Dir(f.FilePath), f.FileSize}, true
	}
	// byDirSec buckets renamedWholeFile, whose sizes may differ.
	type dirSec struct {
		dir string
		sec int
	}
	byDirSec := map[dirSec][]int{}
	dirSecKey := func(f BookFile) (dirSec, bool) {
		sec, known := f.DurationSec()
		return dirSec{filepath.Dir(f.FilePath), sec}, known && sec >= renamedCopyMinSec && f.FilePath != ""
	}
	// whole are the kept rows that each last as long as the whole book.
	var whole []int
	restarting := restartingNameDirs(files, slot)
	copyOfKept := func(f BookFile, kept []int) bool {
		for _, j := range kept {
			if perDiscNameOnly(f, files[j], restarting) {
				continue
			}
			if wholeBookTwins(f, files[j], wholeSec) {
				return true
			}
			if !crossDir && filepath.Dir(f.FilePath) != filepath.Dir(files[j].FilePath) {
				continue
			}
			if IsBookFileCopy(f, files[j]) {
				return true
			}
		}
		return false
	}
	for _, i := range order {
		f := files[i]
		var names []string
		if f.FileSize > 0 { // an unmeasured size is no name evidence
			names = bookFileNames(f)
		}
		matched := f.FileHash != "" && copyOfKept(f, byHash[f.FileHash])
		for n := 0; !matched && n < len(names); n++ {
			matched = copyOfKept(f, byName[nameSize{names[n], f.FileSize}])
		}
		dk, hasDK := dirSizeKey(f)
		if !matched && hasDK {
			matched = copyOfKept(f, byDirSize[dk])
		}
		sk, hasSK := dirSecKey(f)
		for d := -1; !matched && hasSK && d <= 1; d++ {
			matched = copyOfKept(f, byDirSec[dirSec{sk.dir, sk.sec + d}])
		}
		isWhole := lastsWholeBook(f, wholeSec)
		if !matched && isWhole {
			matched = copyOfKept(f, whole)
		}
		if matched {
			isCopy[i] = true
			continue
		}
		if isWhole {
			whole = append(whole, i)
		}
		if hasSK {
			byDirSec[sk] = append(byDirSec[sk], i)
		}
		if f.FileHash != "" {
			byHash[f.FileHash] = append(byHash[f.FileHash], i)
		}
		for _, n := range names {
			k := nameSize{n, f.FileSize}
			byName[k] = append(byName[k], i)
		}
		if hasDK {
			byDirSize[dk] = append(byDirSize[dk], i)
		}
	}
	return isCopy
}

// restartingNameMinSizes is how many different known sizes one original name
// must have inside one directory before the original names there are read as
// restarting per disc. Three, not two: a library copy and an older retagged
// copy of the same track already give one name two sizes.
const restartingNameMinSizes = 3

// restartingNameDirs returns the directories whose rows' original names
// restart per disc. Organize puts the tracks of a CD rip in one folder under
// new names and keeps "Track01.mp3" of every disc as the OriginalFilename, so
// there the original name says which position on a disc a track had, not which
// track it is. The verdict is for the directory, not for one name: the short
// tracks that collide in size may be the only ones under their own name (a
// 2-second Track01 on each of seven discs, 20,480 bytes each, 2026-12-22,
// "Second Foundation"), while the other names give the layout away.
func restartingNameDirs(files []BookFile, slot []bool) map[string]bool {
	type dirName struct{ dir, name string }
	sizes := map[dirName][]int64{}
	restarting := map[string]bool{}
	for i := range files {
		f := &files[i]
		if slot[i] || f.OriginalFilename == "" || f.FilePath == "" || f.FileSize <= 0 {
			continue
		}
		k := dirName{filepath.Dir(f.FilePath), stripCopySuffix(f.OriginalFilename)}
		if restarting[k.dir] || slices.Contains(sizes[k], f.FileSize) {
			continue
		}
		sizes[k] = append(sizes[k], f.FileSize)
		if len(sizes[k]) >= restartingNameMinSizes {
			restarting[k.dir] = true
		}
	}
	return restarting
}

// perDiscNameOnly reports whether nothing but an original name that restarts
// per disc would make a and b copies: they sit in one directory where the
// original names restart, share no hash, and something says they are two
// different tracks. That is either two different track numbers, or one file name
// numbered twice ("Second Foundation - 24.mp3" and "... - 49.mp3"): rips often
// tag every file as track 1, or restart the number on each disc, so equal
// numbers say nothing while organize's own numbering does. A `_copyN` twin
// shares the whole file name, and a version of the track kept under another
// naming ("24.mp3") matches neither, so both are still found.
func perDiscNameOnly(a, b BookFile, restarting map[string]bool) bool {
	if a.FilePath == "" || b.FilePath == "" || a.FileHash != "" && a.FileHash == b.FileHash {
		return false
	}
	if dir := filepath.Dir(a.FilePath); dir != filepath.Dir(b.FilePath) || !restarting[dir] {
		return false
	}
	na, nb := stripCopySuffix(filepath.Base(a.FilePath)), stripCopySuffix(filepath.Base(b.FilePath))
	if na == nb {
		return false
	}
	if a.TrackNumber > 0 && b.TrackNumber > 0 && a.TrackNumber != b.TrackNumber {
		return true
	}
	return numberedSiblings(na, nb)
}

// trailingNumberRe splits a file stem into its text and the number it ends in.
var trailingNumberRe = regexp.MustCompile(`^(.*\D)(\d{1,4})$`)

// numberedSiblings reports whether two file names are one name with two
// different numbers at the end. The name must have text before the number, and
// "07" and "7" are the same number.
func numberedSiblings(a, b string) bool {
	if filepath.Ext(a) != filepath.Ext(b) {
		return false
	}
	ma := trailingNumberRe.FindStringSubmatch(strings.TrimSuffix(a, filepath.Ext(a)))
	mb := trailingNumberRe.FindStringSubmatch(strings.TrimSuffix(b, filepath.Ext(b)))
	return ma != nil && mb != nil && ma[1] == mb[1] &&
		strings.TrimLeft(ma[2], "0") != strings.TrimLeft(mb[2], "0")
}

// keeperLess orders rows by how strongly each should be the row its copy
// cluster counts:
//  1. present on disk, so ABS lists and streams a file that exists. A
//     missing keeper would also exclude its present twin for good, since
//     nothing re-admits a copy;
//  2. inside the book's own folder, so ABS lists the library copy and the
//     book's sums are judged on its own rows. This ranks above a measured
//     duration on purpose: an own row that is still unmeasured, beside an
//     out-of-folder twin that is measured (typically the iTunes copy under
//     books/itunes/**), must stay the counted row. Keeping the twin instead
//     made zero_rows_only skip the whole book as "itunes" (a counted row
//     under the frozen tree), left the own zero rows unfilled on every run,
//     and made ABS stream the iTunes file. The book reads short until the
//     duration backfill fills the counted own row;
//  3. outside the frozen iTunes tree (pathutil.UnderFrozenITunesTree), for
//     the same reason as rule 2, in the case rule 2 cannot decide: a cluster
//     with no own-folder row, whose rows all lie elsewhere. Keeping a
//     books/itunes/** row there when a non-iTunes twin exists made
//     zero_rows_only skip the whole book as "itunes" all the same. The frozen
//     rule is the one shared predicate, so this choice and the duration
//     job's iTunes skip can never disagree about which rows are frozen;
//  4. a known duration (> 0), so among present rows on the same side of the
//     own folder and of the iTunes tree, excluding a copy never drops a
//     measured duration. (A present unmeasured row beats a missing measured
//     twin: the book reads short until the next duration backfill fills that
//     counted zero row, rather than listing a dead track.);
//  5. a name without organize's `_copyN` suffix (the original);
//  6. original row order.
//
// frozen[i] is pathutil.UnderFrozenITunesTree(files[i].FilePath), computed
// once by the caller.
func keeperLess(files []BookFile, inside, frozen []bool, a, b int) bool {
	fa, fb := &files[a], &files[b]
	if fa.Missing != fb.Missing {
		return !fa.Missing
	}
	if inside[a] != inside[b] {
		return inside[a]
	}
	if frozen[a] != frozen[b] {
		return !frozen[a]
	}
	_, ka := fa.DurationSec()
	_, kb := fb.DurationSec()
	if ka != kb {
		return ka
	}
	if ca, cb := hasCopySuffix(fa.FilePath), hasCopySuffix(fb.FilePath); ca != cb {
		return !ca
	}
	return a < b
}

// IsBookFileCopy reports whether a is a copy of b. It is a copy when EITHER:
//   - both carry the same non-empty FileHash and their sizes do not
//     conflict; OR
//   - they share a file name, have the same known FileSize (> 0: an
//     unmeasured size is no evidence), and their durations agree.
//
// A shared hash is not enough on its own: legacy rows carry
// scanner.ComputeSegmentFileHash, a SHA-256 of the first 1 MB only, so
// distinct tracks that share an opening (identical album-only tags and a large
// embedded cover) share a hash. Such tracks almost always differ in size, so
// sizes that are both known (> 0) and differ veto the hash. An unknown size
// does not veto: some hash writers (SetBookFileHash, extract-wav-clips) set
// the hash without the size. The canonical chunked hash digests the size, so
// for current rows the veto never fires on a true copy.
//
// Durations deliberately do NOT veto a hash match: the two rows' durations
// can come from different measurements (iTunes' Total Time on the iTunes
// twin, the fingerprint or ffprobe duration the backfill writes on the own
// row), which drift by more than 1 s on VBR files. A duration veto would
// split a byte-identical pair and count that track twice.
//
// Names are a non-empty OriginalFilename or the base name of FilePath,
// compared across both, with organize's `_copyN` collision suffix removed from
// the stem ("01_copy1.m4a" is named "01.m4a"). A `_copyN` file of a DIFFERENT
// size is still not a copy: organize suffixes distinct files too.
//
// Durations agree when both are known (> 0) and within 1 s, or both are
// unknown. One known and one unknown agree only when both rows sit in the
// same directory — where organize puts a `_copyN` twin — so across folders a
// zero-duration row is never called a copy of a measured one on name and size
// alone.
//
// Name evidence never counts between two rows in different "<Book> - N"
// chapter folders of one book folder (internal/chaptershape): that layout
// gives every chapter the same file name (`The Shining - 3/58.MP3`), so there
// the shared name is the layout, not a copy. The same holds for two disc folders
// of one set (`CD 02/Track01.mp3`, `CD 03/Track01.mp3`). A shared hash still
// counts.
//
// Nor does any evidence but a shared hash count between two rows whose paths
// name different time ranges of a recording (differentTimeRanges): a tool that
// cuts a recording into equal pieces makes files of one size and length, and
// when the range is in the folder name the files can share a name as well.
//
// Different track numbers do not veto a name match: a combine stamps 1..N on
// every row it is given (internal/dedup), true copies included. They do inside
// a folder whose original names restart per disc; that takes the whole book's
// rows to see, so markBookFileCopies decides it (perDiscNameOnly).
//
// A third case needs no shared name (wholeFileTwins): two rows in one
// directory with the same known size and the same measured duration of at
// least wholeFileCopyMinSec, whose track numbers do not differ. That is one
// whole-book file kept twice under different names with retagged contents
// (2026-12-20, "The Long Way Home": "Darlington Romances 1 - The Long Way
// Home.mp3" beside "The Long Way Home - 01 - 01.mp3", 217,133,125 bytes and
// 27,130 s each, both tagged track 1, different hashes); summing them showed
// a 7h 32m book as 15h 4m and made the dedup queue call it a different
// recording. Chapters are not hours long to the byte and second each, and a
// numbered split carries different track numbers.
//
// A fourth case ignores the track numbers and lets the sizes differ by a tag
// edit, on stronger name evidence instead: see renamedWholeFile.
//
// A fifth case needs the book, so markBookFileCopies decides it: see
// wholeBookTwins.
func IsBookFileCopy(a, b BookFile) bool {
	if a.FileHash != "" && a.FileHash == b.FileHash && !knownSizesConflict(a, b) {
		return true
	}
	// Also for a shared hash over two sizes: one row's hash or size is stale, and
	// only the names, lengths and near-equal sizes can still pair them.
	if renamedWholeFile(a, b) {
		return true
	}
	if a.FileSize <= 0 || a.FileSize != b.FileSize {
		return false
	}
	sameDir := a.FilePath != "" && filepath.Dir(a.FilePath) == filepath.Dir(b.FilePath)
	if knownDurationsConflict(a, b) {
		return false
	}
	_, aKnown := a.DurationSec()
	_, bKnown := b.DurationSec()
	if aKnown != bKnown && !sameDir {
		return false
	}
	if differentTimeRanges(a.FilePath, b.FilePath) {
		return false
	}
	if sameDir && wholeFileTwins(a, b) {
		return true
	}
	if !sameDir && (chapterFolderSiblings(a.FilePath, b.FilePath) || chaptershape.DiscFolderSiblings(a.FilePath, b.FilePath)) {
		return false
	}
	for _, x := range bookFileNames(a) {
		if slices.Contains(bookFileNames(b), x) {
			return true
		}
	}
	return false
}

// wholeFileCopyMinSec is the shortest measured duration at which two
// same-directory, same-size, same-length rows are read as one file kept twice
// rather than two parts. Matches the duration backfill's wholeBookCopyMinSec.
const wholeFileCopyMinSec = 3600

// wholeFileTwins reports whether a and b (already known to share a directory
// and a size > 0) both carry a measured duration of at least
// wholeFileCopyMinSec within 1 s of each other, and do not carry two
// different track numbers.
func wholeFileTwins(a, b BookFile) bool {
	aSec, aKnown := a.DurationSec()
	bSec, bKnown := b.DurationSec()
	if !aKnown || !bKnown || aSec < wholeFileCopyMinSec || bSec < wholeFileCopyMinSec {
		return false
	}
	if d := aSec - bSec; d > 1 || d < -1 {
		return false
	}
	return a.TrackNumber <= 0 || b.TrackNumber <= 0 || a.TrackNumber == b.TrackNumber
}

// renamedCopyMinSec is the shortest measured duration at which renamedWholeFile
// reads two rows of one size as one file. Rows whose sizes differ need
// wholeFileCopyMinSec.
const renamedCopyMinSec = 600

// renamedWholeFile reports whether a and b are one whole-book file kept twice in
// a directory under organize's old and new names: "Title.m4b" beside "Title -
// Author - read by Narrator.m4b", or a `_copyN` twin. The lengths agree within
// 1 s and the sizes within 0.5% (the tags or the cover were rewritten).
//
// The track numbers are not asked: a combine stamps 1..N on the rows it is given,
// and that kept wholeFileTwins from pairing these (2026-12-22: 374 live books
// showed twice their length). The names carry the proof instead, so a name that
// says which part it is never matches a different one (renamedTitle).
func renamedWholeFile(a, b BookFile) bool {
	aSec, aKnown := a.DurationSec()
	bSec, bKnown := b.DurationSec()
	if !aKnown || !bKnown || a.FileSize <= 0 || b.FileSize <= 0 || a.FilePath == "" ||
		filepath.Dir(a.FilePath) != filepath.Dir(b.FilePath) || knownDurationsConflict(a, b) {
		return false
	}
	minSec := renamedCopyMinSec
	if a.FileSize != b.FileSize {
		minSec = wholeFileCopyMinSec
		if diff := max(a.FileSize, b.FileSize) - min(a.FileSize, b.FileSize); diff > max(a.FileSize, b.FileSize)/200 {
			return false
		}
	}
	return aSec >= minSec && bSec >= minSec && renamedTitle(a.FilePath, b.FilePath) &&
		!differentTimeRanges(a.FilePath, b.FilePath)
}

// wholeBookTolerancePerc is how far one file may be from the book's stated
// runtime and still be read as the whole book. Measured 2026-12-23 over the 2,588
// pairs of equal-length files in books with a stated runtime: 305 are within 0.5%
// of it, 2,238 are at most 80% of it (pieces), and 45 lie elsewhere.
const wholeBookTolerancePerc = 2

// statedRuntimeSec is the runtime the catalog states for the book, 0 when none is
// stored.
func statedRuntimeSec(book *Book) int {
	if book == nil || book.AudibleRuntimeMin == nil || *book.AudibleRuntimeMin <= 0 {
		return 0
	}
	return *book.AudibleRuntimeMin * 60
}

// lastsWholeBook reports whether f alone lasts as long as the whole book.
func lastsWholeBook(f BookFile, wholeSec int) bool {
	sec, known := f.DurationSec()
	return known && sec >= wholeFileCopyMinSec && lastsAbout(sec, wholeSec)
}

// lastsAbout reports whether sec is the stated runtime wholeSec, within
// wholeBookTolerancePerc. No stated runtime (0) is never matched.
func lastsAbout(sec, wholeSec int) bool {
	return wholeSec > 0 && max(sec-wholeSec, wholeSec-sec)*100 <= wholeSec*wholeBookTolerancePerc
}

// wholeBookTwins reports whether a and b are one whole-book file kept twice,
// shown by the book's stated runtime: each alone lasts as long as the whole book,
// so neither can be another part of it, and their lengths agree within 1 s.
//
// Names, sizes and track numbers are not asked. Organize numbers the rows of a
// combined book ("Title - 01.m4b", "Title - 02.m4b"), and an equal-length split
// is numbered the same way with equal sizes, so none of those tells a copy from a
// part. The runtime does: two halves add up to it, two copies each reach it.
func wholeBookTwins(a, b BookFile, wholeSec int) bool {
	return lastsWholeBook(a, wholeSec) && lastsWholeBook(b, wholeSec) &&
		!knownDurationsConflict(a, b) && !differentTimeRanges(a.FilePath, b.FilePath)
}

// partsBesideWholeMin is how many other files must add up to one file before
// their lengths alone show that the file is the whole book. Two or three files
// do so by chance: "The Churn" is Part One, 4,148 s, beside its credits and Part
// Two, 4,135 s together.
const partsBesideWholeMin = 5

// markPartsBesideWhole marks the parts of a book that is also there as one file:
// the longest counted row lasts as long as all the others together (1%), so
// playing them all plays the book twice. The single file is the one that counts,
// because its order cannot be wrong.
//
// A stated runtime decides: the single file must match it, or the long file may be
// the first half, or one book of an omnibus. Without one, partsBesideWholeMin parts
// are needed. Missing rows leave the book alone, since what is gone cannot be
// compared.
//
// Measured 2026-12-23 over the visible books with four or more files: 44 single
// files are within 0.75% of the rest, nearly all within 0.1%, and the next one is
// 2% off.
func markPartsBesideWhole(files []BookFile, isCopy, slot []bool, wholeSec int) {
	longest, longestSec, total := -1, 0, 0
	var parts []int
	for i := range files {
		if slot[i] || isCopy[i] {
			continue
		}
		sec, known := files[i].DurationSec()
		if files[i].Missing || !known {
			return
		}
		total += sec
		parts = append(parts, i)
		if sec > longestSec {
			longest, longestSec = i, sec
		}
	}
	rest := total - longestSec
	if len(parts) < 3 || longestSec < wholeFileCopyMinSec || max(rest-longestSec, longestSec-rest)*100 > longestSec {
		return
	}
	if wholeSec > 0 && !lastsAbout(longestSec, wholeSec) || wholeSec <= 0 && len(parts)-1 < partsBesideWholeMin {
		return
	}
	for _, i := range parts {
		isCopy[i] = i != longest
	}
}

// markDeadRows marks the missing rows of a book whose present rows alone last as
// long as its stated runtime: such a row is left over from an earlier layout, and
// a player would only get a track it cannot play. Without a stated runtime, or
// when the present rows are not the whole book, the missing rows keep counting:
// they may be chapters the disk lacks.
//
// The tolerance is wide enough to hide a chapter (2% of 30 hours is 36 minutes),
// so each missing row is asked whether it could be what the present rows are short
// of, and keeps counting if so. A known length must be longer than the shortfall by
// that same tolerance to be a leftover, because the catalog may state the book that
// much too short. A row of unknown length is a leftover only when nothing is short;
// runtimeRoundingSec allows for the runtime being stated in minutes.
//
// Two cases stay open: a catalog runtime more than the tolerance below the complete
// recording, and a lost chapter of unknown length when the runtime is stated too
// short by about that chapter.
func markDeadRows(files []BookFile, isCopy, slot []bool, wholeSec int) {
	present := 0
	for i := range files {
		if slot[i] || isCopy[i] || files[i].Missing {
			continue
		}
		sec, known := files[i].DurationSec()
		if !known {
			return
		}
		present += sec
	}
	if !lastsAbout(present, wholeSec) {
		return
	}
	short := wholeSec - present
	tolerance := max(runtimeRoundingSec, wholeSec*wholeBookTolerancePerc/100)
	for i := range files {
		if slot[i] || isCopy[i] || !files[i].Missing {
			continue
		}
		if sec, known := files[i].DurationSec(); known && sec > short+tolerance || !known && short <= runtimeRoundingSec {
			isCopy[i] = true
		}
	}
}

// markDeadTwins marks the missing rows that are an earlier copy of the book's one
// present file, for the books markDeadRows cannot judge: those without a stated
// runtime, and rows of unknown length when the runtime leaves a gap.
//
// The proof is what two parts of a book never share: one title that names no
// part, in folders that name no different part either (deadTwin). Equal lengths
// prove nothing, since a book cut in equal parts has them too. A stated runtime
// the present file does not reach stops it: then something really is missing.
func markDeadTwins(files []BookFile, isCopy, slot []bool, wholeSec int) {
	present := -1
	for i := range files {
		if slot[i] || isCopy[i] || files[i].Missing {
			continue
		}
		if present >= 0 {
			return
		}
		present = i
	}
	if present < 0 {
		return
	}
	sec, known := files[present].DurationSec()
	if !known || sec < wholeFileCopyMinSec || wholeSec > 0 && !lastsAbout(sec, wholeSec) {
		return
	}
	for i := range files {
		if !slot[i] && !isCopy[i] && files[i].Missing && deadTwin(files[i], files[present]) {
			isCopy[i] = true
		}
	}
}

// deadTwinSec is how far apart two measurements of one recording may be. Measured
// 2026-12-27 over the 16 visible books without a stated runtime whose missing rows
// all last about as long as the one present file: 15 agree within 2 s, and the
// other is a second part 122 s (0.6%) longer than the first.
const deadTwinSec = 2

// deadTwin reports whether the missing row gone was an earlier copy of the file
// here, which plays: one title without a part word or number of its own
// (renamedTitle), folders that name no different part, no different disc or time
// range, and one length when both are known. "B - 01" and "B - 02" stay two parts
// even at one length: a book can be cut in two equal halves ("Curious Wine"), and
// only a stated runtime tells those from a copy.
//
// The track numbers are asked only when gone was never measured. A combine stamps
// 1..N on every row it is given, copies included (see renamedWholeFile).
func deadTwin(gone, here BookFile) bool {
	if gone.FilePath == "" || here.FilePath == "" || differentTimeRanges(gone.FilePath, here.FilePath) ||
		differentNumbers(gone.DiscNumber, here.DiscNumber) {
		return false
	}
	hereSec, _ := here.DurationSec()
	if sec, known := gone.DurationSec(); known {
		if max(sec-hereSec, hereSec-sec) > deadTwinSec {
			return false
		}
	} else if differentNumbers(gone.TrackNumber, here.TrackNumber) {
		return false
	}
	// The format may have changed, so the extension is not compared.
	noExt := func(p string) string { return strings.TrimSuffix(p, filepath.Ext(p)) + ".x" }
	marks := func(p string) []string {
		return partWordRe.FindAllString(strings.ToLower(filepath.Base(filepath.Dir(p))), -1)
	}
	return renamedTitle(noExt(gone.FilePath), noExt(here.FilePath)) &&
		slices.Equal(marks(gone.FilePath), marks(here.FilePath))
}

// differentNumbers reports whether two track or disc numbers are both set and
// differ.
func differentNumbers(a, b int) bool { return a > 0 && b > 0 && a != b }

// runtimeRoundingSec is how far a runtime stated in minutes may be from the length
// of the very same recording.
const runtimeRoundingSec = 60

// partWordRe finds what a name uses to say it is one part of several.
var partWordRe = regexp.MustCompile(`(?i)\d|\b(?:part|disc|disk|cd|side|half|volume|vol|section|track|chapter)\b`)

// readByRe finds the narrator part of organize's file name.
var readByRe = regexp.MustCompile(`(?i) - read by `)

// renamedTitle reports whether two file names are one title with and without the
// " - Author - read by Narrator" that organize appends, or with two different
// ones. What is appended may not name a part or hold a digit, so "Title - Part
// Two" and "Title 2" are never the title's own file.
func renamedTitle(a, b string) bool {
	if !strings.EqualFold(filepath.Ext(a), filepath.Ext(b)) {
		return false
	}
	stem := func(p string) string {
		n := stripCopySuffix(filepath.Base(p))
		return strings.TrimSuffix(n, filepath.Ext(n))
	}
	sa, sb := stem(a), stem(b)
	if len(sa) > len(sb) {
		sa, sb = sb, sa
	}
	if sa == "" || sa == sb {
		return sa != ""
	}
	if rest, ok := strings.CutPrefix(sb, sa); ok {
		return strings.HasPrefix(rest, " - ") && !partWordRe.MatchString(rest)
	}
	// Two narrators for one title and author: what comes before must agree.
	la, lb := readByRe.FindStringIndex(sa), readByRe.FindStringIndex(sb)
	return la != nil && lb != nil && sa[:la[0]] == sb[:lb[0]] &&
		!partWordRe.MatchString(sa[la[0]:]) && !partWordRe.MatchString(sb[lb[0]:])
}

// knownSizesConflict reports whether both rows carry a known size (> 0) and
// the sizes differ.
func knownSizesConflict(a, b BookFile) bool {
	return a.FileSize > 0 && b.FileSize > 0 && a.FileSize != b.FileSize
}

// knownDurationsConflict reports whether both rows carry a known duration
// (> 0) more than 1 s apart.
func knownDurationsConflict(a, b BookFile) bool {
	aSec, aKnown := a.DurationSec()
	bSec, bKnown := b.DurationSec()
	if !aKnown || !bKnown {
		return false
	}
	d := aSec - bSec
	return d > 1 || d < -1
}

// copySuffixRe matches organize's collision suffix at the end of a file stem,
// "<stem>_copy<N>" (nextAvailableTargetPath in internal/organizer).
var copySuffixRe = regexp.MustCompile(`_copy\d+$`)

// stripCopySuffix removes a `_copyN` suffix from name's stem. A stem that is
// nothing but the suffix is left alone.
func stripCopySuffix(name string) string {
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	if loc := copySuffixRe.FindStringIndex(stem); loc != nil && loc[0] > 0 {
		return stem[:loc[0]] + ext
	}
	return name
}

// hasCopySuffix reports whether path's file name carries a `_copyN` suffix.
func hasCopySuffix(path string) bool {
	if path == "" {
		return false
	}
	base := filepath.Base(path)
	return stripCopySuffix(base) != base
}

// chapterFolderSiblings reports whether a and b sit in chapter folders
// ("<prefix> - N") of the same book folder with the same prefix.
func chapterFolderSiblings(a, b string) bool {
	pa, xa, ok := chaptershape.IsChapterFolderFile(a)
	if !ok {
		return false
	}
	pb, xb, ok := chaptershape.IsChapterFolderFile(b)
	return ok && pa == pb && chaptershape.NormPrefix(xa) == chaptershape.NormPrefix(xb)
}

// differentTimeRanges reports whether both paths say which stretch of a
// recording they hold ("X_071m_28s__142m_57s") and the stretches differ.
func differentTimeRanges(a, b string) bool {
	ra, ok := pathTimeRange(a)
	if !ok {
		return false
	}
	rb, ok := pathTimeRange(b)
	return ok && (ra.Start != rb.Start || ra.End != rb.End)
}

// pathTimeRange reads the time range off the file name, else off the nearest
// folder that carries one.
func pathTimeRange(p string) (trackseq.TimeRange, bool) {
	base := stripCopySuffix(filepath.Base(p))
	if r, ok := trackseq.ParseTimeRange(strings.TrimSuffix(base, filepath.Ext(base))); ok {
		return r, true
	}
	for dir := filepath.Dir(p); dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if r, ok := trackseq.ParseTimeRange(filepath.Base(dir)); ok {
			return r, true
		}
	}
	return trackseq.TimeRange{}, false
}

// bookFileNames are the distinct non-empty names a row is known by, with the
// `_copyN` suffix removed.
func bookFileNames(f BookFile) []string {
	var out []string
	if f.OriginalFilename != "" {
		out = append(out, stripCopySuffix(f.OriginalFilename))
	}
	if f.FilePath != "" {
		if n := stripCopySuffix(filepath.Base(f.FilePath)); len(out) == 0 || out[0] != n {
			out = append(out, n)
		}
	}
	return out
}

// BookOwnFolder derives the book's own folder from its library path.
// Exported so callers outside this package (the version purge guard) apply the
// same rule instead of restating it: Book.FilePath is the containing FOLDER for
// a multi-file book, so the result equals filepath.Clean(p) exactly when p is
// that folder, and is its parent directory when p is a file.
// FilePath is a FILE (so its directory is the folder) only when it is one of
// the rows' paths or carries an audio extension; otherwise it is the folder
// itself. Deciding "directory" from "some row lies under it" would be wrong
// the other way: with no row under it, Dir(FilePath) climbs to the author
// folder, where sibling copies would then count as own.
func BookOwnFolder(p string, files []BookFile) string {
	if p == "" {
		return ""
	}
	isFile := ownFolderAudioExt[strings.ToLower(filepath.Ext(p))]
	for i := 0; !isFile && i < len(files); i++ {
		isFile = files[i].FilePath == p
	}
	dir := filepath.Clean(p)
	if isFile {
		dir = filepath.Dir(dir)
	}
	// A root or relative "." would contain every row: no own folder.
	if dir == "/" || dir == "." || dir == string(filepath.Separator) {
		return ""
	}
	return dir
}

// ownFolderAudioExt are the extensions that mark Book.FilePath as a file.
var ownFolderAudioExt = map[string]bool{
	".m4b": true, ".m4a": true, ".mp3": true, ".mp4": true, ".aac": true,
	".flac": true, ".ogg": true, ".oga": true, ".opus": true, ".wma": true,
	".wav": true, ".aax": true, ".aa": true, ".aif": true, ".aiff": true,
}
