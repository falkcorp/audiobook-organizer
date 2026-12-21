// file: internal/scanner/whole_book_groups.go
// guid: 3629347f-76e5-41ba-a829-20606ceb059a

package scanner

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/dhowden/tag"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/wholebooks"
)

// wholeBookMinBytes is the size below which a file cannot be a whole book
// (wholebooks.MinBookSec at about 16 kbps). splitWholeBookGroups only probes a
// group with two or more files this large, so an ordinary folder of chapters
// costs a stat per file and nothing more.
const wholeBookMinBytes = 20 << 20

// wholeBookMaxFiles bounds the groups splitWholeBookGroups looks at. A shelf
// of whole books holds a handful to a few dozen; a larger group is chapters.
const wholeBookMaxFiles = 64

// splitWholeBookGroups breaks up every NEW multi-file group whose files are
// several whole books (wholebooks.Detect) into one book per file.
//
// Why. The grouping rules read names and tags, never lengths, so a folder of
// "Death Cultivator - 01/02/03.m4b" -- three nine-hour novels, numbered, with
// one album artist -- passed the multi-file detector and became one 27.7-hour
// book "Death Cultivator 1", matched to book 1 in the review queue (prod,
// 2026-12-20). The census that day found about 250 primary books of that
// shape.
//
// Only a group none of whose files has a book_file row yet is split. A group
// that existing books already own is left to deferGroupsToOwnership and the
// books as they are: splitting an existing book is a reviewed repair with an
// undo, not something a rescan does on its own. A store that cannot answer
// keeps the group, as before this guard.
func splitWholeBookGroups(ctx context.Context, books []Book) []Book {
	if !groupingRuleOn(ruleWholeBooksGuard) {
		return books
	}
	var out []Book
	for i := range books {
		b := books[i]
		parts := wholeBookParts(ctx, &b)
		if ctx.Err() != nil {
			return nil
		}
		if parts == nil {
			out = append(out, b)
			continue
		}
		out = append(out, parts...)
	}
	return out
}

// wholeBookParts returns the one-book-per-file split of b, or nil to keep b.
func wholeBookParts(ctx context.Context, b *Book) []Book {
	if b.timeRange {
		return nil // stretches of one recording, however long each one is
	}
	var files []string
	switch {
	case len(b.SegmentFiles) > 1:
		files = b.SegmentFiles
	case len(b.directoryFiles) > 1:
		files = b.directoryFiles
	default:
		return nil
	}
	if len(files) > wholeBookMaxFiles {
		return nil
	}
	big := 0
	for _, f := range files {
		if fi, err := os.Stat(f); err == nil && fi.Size() >= wholeBookMinBytes {
			big++
		}
	}
	if big < 2 || !groupUnowned(files) {
		return nil
	}
	durations, err := readGroupDurations(ctx, files)
	if err != nil {
		return nil
	}
	in := make([]wholebooks.File, len(files))
	for i, f := range files {
		title, album := quickReadTitleAlbum(f)
		var size int64
		if fi, err := os.Stat(f); err == nil {
			size = fi.Size()
		}
		in[i] = wholebooks.File{Name: filepath.Base(f), Title: title, Album: album, DurationSec: durations[i], Size: size}
	}
	v := wholebooks.Detect(in)
	if !v.Several {
		return nil
	}
	logger.InfoCtx(ctx, "scanner split a group of whole books into one book per file",
		"dir", filepath.Dir(files[0]), "files", len(files), "books", v.Books, "reason", string(v.Reason))
	parts := make([]Book, len(files))
	for i, f := range files {
		parts[i] = Book{FilePath: f, Format: strings.ToLower(filepath.Ext(f))}
	}
	return parts
}

// groupUnowned reports whether no file of the group has a book_file row of
// any book. false when the store is unavailable or cannot answer completely.
func groupUnowned(files []string) bool {
	store := getStore()
	if store == nil {
		return false
	}
	for _, f := range files {
		rows, err := database.BookFileRowsAtPathStrict(store, f)
		if err != nil || len(rows) > 0 {
			return false
		}
	}
	return true
}

// quickReadTitleAlbum reads a file's title and album tags in one pass; empty
// strings when the tags cannot be read. A package var so tests can supply
// tags without real audio.
var quickReadTitleAlbum = func(path string) (title, album string) {
	f, err := os.Open(path)
	if err != nil {
		return "", ""
	}
	defer f.Close()
	m, err := tag.ReadFrom(f)
	if err != nil {
		return "", ""
	}
	return strings.TrimSpace(m.Title()), strings.TrimSpace(m.Album())
}
