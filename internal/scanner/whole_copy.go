// file: internal/scanner/whole_copy.go
// guid: f2962ee6-bdba-4fdc-baa1-e4f407e3e192

package scanner

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// wholeCopySlack is how far a whole-book file's length may be from the sum of
// its chapters: splitting and re-encoding shift it by seconds.
const wholeCopySlack = 0.02

// splitWholeCopies takes a whole-book file out of a group that also holds the
// same book as chapters ("Dune.m4b" beside "Dune - 01.mp3" ... "Dune -
// 20.mp3"). Together they made one book that plays everything twice. They
// become two books, each naming the other's files (Book.copyPaths) so the save
// links them as versions of one book.
//
// A book that already owns both sides stays as it is: taking a file away from
// an existing book is a reviewed repair with an undo.
func splitWholeCopies(ctx context.Context, books []Book) []Book {
	if !groupingRuleOn(ruleWholeCopy) {
		return books
	}
	out := make([]Book, 0, len(books))
	for i := range books {
		if whole, chapters, ok := wholeCopyOf(ctx, &books[i]); ok {
			out = append(out, whole, chapters)
			continue
		}
		if ctx.Err() != nil {
			return nil
		}
		out = append(out, books[i])
	}
	return out
}

// wholeCopyOf splits b into its whole-book file and its chapters. ok is false
// unless exactly one file has no number in its name, there are three or more
// others that all have one, every length is known, and the one file runs as
// long as the others together.
func wholeCopyOf(ctx context.Context, b *Book) (whole, chapters Book, ok bool) {
	files := b.SegmentFiles
	if len(files) <= 1 {
		files = b.directoryFiles
	}
	if b.timeRange || b.discWork != "" || len(files) < 4 {
		return Book{}, Book{}, false
	}
	at := -1
	for i, f := range files {
		if _, kind := chapterGroupKey(strings.TrimSuffix(filepath.Base(f), filepath.Ext(f))); kind != chapterKeyNone {
			continue
		}
		if at >= 0 {
			return Book{}, Book{}, false
		}
		at = i
	}
	if at < 0 {
		return Book{}, Book{}, false
	}
	if fi, err := os.Stat(files[at]); err != nil || fi.Size() < wholeBookMinBytes {
		return Book{}, Book{}, false // a short extra: no need to read lengths
	}
	durations, err := readGroupDurations(ctx, files)
	if err != nil || slices.Min(durations) <= 0 {
		return Book{}, Book{}, false
	}
	rest := -durations[at]
	for _, d := range durations {
		rest += d
	}
	if diff := float64(rest - durations[at]); max(diff, -diff) > wholeCopySlack*float64(rest) {
		return Book{}, Book{}, false
	}
	segs := slices.Delete(slices.Clone(files), at, at+1)
	if !ownedApart(files[at], segs) {
		return Book{}, Book{}, false
	}
	logger.InfoCtx(ctx, "scanner split a whole-book file from the chapters of the same book",
		"dir", filepath.Dir(files[at]), "chapters", len(segs), "sec", rest)
	whole = Book{FilePath: files[at], Format: strings.ToLower(filepath.Ext(files[at])), copyPaths: segs}
	chapters = Book{FilePath: segs[0], Format: strings.ToLower(filepath.Ext(segs[0])), SegmentFiles: segs, copyPaths: files[at : at+1]}
	return whole, chapters, true
}

// ownedApart reports that no book has a row of both file and one of others.
// false when the store is unavailable or cannot answer completely.
func ownedApart(file string, others []string) bool {
	store := getStore()
	if store == nil {
		return false
	}
	owners := map[string]bool{}
	rows, err := database.BookFileRowsAtPathStrict(store, file)
	if err != nil {
		return false
	}
	for i := range rows {
		owners[rows[i].BookID] = true
	}
	if len(owners) == 0 {
		return true
	}
	for _, f := range others {
		rows, err := database.BookFileRowsAtPathStrict(store, f)
		if err != nil || slices.ContainsFunc(rows, func(r database.BookFile) bool { return owners[r.BookID] }) {
			return false
		}
	}
	return true
}
