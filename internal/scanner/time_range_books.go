// file: internal/scanner/time_range_books.go
// guid: b38f58cd-ec84-4917-97be-137a1decbd04

package scanner

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/dhowden/tag"

	"github.com/falkcorp/audiobook-organizer/internal/chaptershape"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/trackseq"
	"github.com/falkcorp/audiobook-organizer/internal/util"
)

// timeRangeBooks takes the recordings a splitting tool cut up
// (trackseq.GroupTimeRanges) out of one folder's files: one book per
// recording, its files in playing order, and the files that are no such piece.
//
// Files of different formats are grouped apart: the same recording cut twice,
// once to mp3 and once to m4a, is two copies. A set over maxDirectoryBookFiles
// is left to the ordinary rules, which own that ceiling.
//
// Until 2026-12-21 no rule could read these names, so eleven Star Wars
// audiobooks (107 files) stood in the library as one "book" per hour of audio,
// titled "056m_16s_43h__112m_32s_86h - Unknown Author".
func timeRangeBooks(ctx context.Context, files []string) (books []Book, rest []string) {
	byExt := map[string][]string{}
	var exts []string
	for _, f := range files {
		ext := strings.ToLower(filepath.Ext(f))
		if _, seen := byExt[ext]; !seen {
			exts = append(exts, ext)
		}
		byExt[ext] = append(byExt[ext], f)
	}
	claimed := map[string]bool{}
	for _, ext := range exts {
		group := byExt[ext]
		stems := make([]string, len(group))
		for i, f := range group {
			stems[i] = stemOf(f)
		}
		for _, set := range trackseq.GroupTimeRanges(stems) {
			if len(set.Order) > maxDirectoryBookFiles {
				continue
			}
			segs := make([]string, len(set.Order))
			for i, idx := range set.Order {
				segs[i] = group[idx]
				claimed[group[idx]] = true
			}
			logger.InfoCtx(ctx, "scanner grouped a split recording's pieces as one book",
				"dir", filepath.Dir(segs[0]), "count", len(segs), "name", set.Name)
			books = append(books, Book{
				FilePath:      segs[0],
				Format:        ext,
				SegmentFiles:  segs,
				timeRange:     true,
				timeRangeName: set.Name,
			})
		}
	}
	for _, f := range files {
		if !claimed[f] {
			rest = append(rest, f)
		}
	}
	return books, rest
}

// nameFromTimeRange replaces the title and author of bm, a split recording's
// metadata, wherever they did not come from a real tag. What bm carries for an
// untagged piece is parsed from that piece's name, range and all: "Outbound
// Flight_000m_00s__063m_07s_64h" in a folder "Abridged" read as the book
// "Abridged" by an author "Outbound Flight".
//
// The recording's own name wins ("Paul S. Kemp - Star Wars - Lords of the
// Sith" credits its author too). Only when its words are run together
// ("StarWarsTheForceUnleashedIIUnab"), or the pieces have no name, is the
// folder's name the better title.
func nameFromTimeRange(book *Book, bm *metadata.AssembledMetadata) {
	title, artist := quickReadTitleArtist(book.SegmentFiles[0])
	if artist == "" {
		bm.Authors, bm.AuthorSource = nil, ""
	}
	if title != "" && !metadata.IsUnsearchableTitle(title) && !metadata.IsUnsearchableTitle(bm.Title) {
		return
	}
	bm.Title, bm.TitleSource = "", metadata.TitleSourceUnknown
	bm.SeriesName, bm.SeriesPosition = "", 0
	if !strings.Contains(book.timeRangeName, " ") && !book.sharesDirectory {
		if folder := folderTitle(filepath.Dir(book.FilePath)); folder != "" {
			bm.Title, bm.TitleSource = folder, metadata.TitleSourceFolder
			return
		}
	}
	if book.timeRangeName == "" {
		return
	}
	named := Book{FilePath: timeRangeNamePath(book)}
	extractInfoFromPath(&named)
	bm.Title, bm.TitleSource = named.Title, metadata.TitleSourceFilename
	bm.SeriesName, bm.SeriesPosition = named.Series, named.Position
	if artist == "" && named.Author != "" {
		bm.Authors = []string{named.Author}
	}
}

var (
	folderNumberRe = regexp.MustCompile(`^\d{1,3}\s*[-.]\s+`)
	folderNoteRe   = regexp.MustCompile(`(?:\s*[(\[][^)\]]*[)\]])+$`)
)

// folderTitle reads "31 - Force Unleashed II (3 BBY)" as "Force Unleashed II":
// a shelf number and trailing notes are not the title. "" when the folder
// names no work.
func folderTitle(dir string) string {
	name := strings.TrimSpace(filepath.Base(dir))
	name = folderNoteRe.ReplaceAllString(folderNumberRe.ReplaceAllString(name, ""), "")
	if metadata.IsGenericDirName(name) || metadata.IsUnsearchableTitle(name) {
		return ""
	}
	return name
}

// quickReadTitleArtist reads a file's title and artist tags; empty strings
// when it has none.
func quickReadTitleArtist(path string) (title, artist string) {
	f, err := os.Open(path)
	if err != nil {
		return "", ""
	}
	defer f.Close()
	m, err := tag.ReadFrom(f)
	if err != nil {
		return "", ""
	}
	artist = m.AlbumArtist()
	if artist == "" {
		artist = m.Artist()
	}
	return strings.TrimSpace(m.Title()), strings.TrimSpace(artist)
}

// timeRangeNamePath is the path a split recording would have had whole.
func timeRangeNamePath(book *Book) string {
	return filepath.Join(filepath.Dir(book.FilePath), book.timeRangeName+filepath.Ext(book.FilePath))
}

// fillInfoFromPath is extractInfoFromPath for the scan's last fallback. A
// book of several files only has its gaps filled: its title was read from
// evidence about the whole book, and the path is the path of one piece. Until
// 2026-12-24 a book whose files name chapters lost its folder's title here to
// its first file ("Prologue") whenever no tag named the author. Such a book is
// read as if it were one file named like its folder.
func fillInfoFromPath(book *Book) {
	if !book.timeRange && !book.sharesDirectory && len(book.SegmentFiles) < 2 {
		extractInfoFromPath(book)
		return
	}
	probe := Book{FilePath: book.FilePath, Author: book.Author, Series: book.Series, Position: book.Position, Narrator: book.Narrator}
	folder := filepath.Dir(book.FilePath)
	if work, ok := chaptershape.PieceWorkFolder(folder); ok {
		folder = work
	}
	switch {
	case book.timeRangeName != "":
		probe.FilePath = timeRangeNamePath(book)
	case book.discWork != "":
		probe.FilePath = filepath.Join(book.discWork, filepath.Base(book.FilePath))
	case !book.sharesDirectory && !book.timeRange && namesWork(context.Background(), folder):
		probe.FilePath = folder + filepath.Ext(book.FilePath)
	}
	extractInfoFromPath(&probe)
	if book.Title == "" {
		book.Title = probe.Title
	}
	if book.Author == "" {
		book.Author = probe.Author
	}
	if book.Series == "" {
		book.Series = probe.Series
	}
	if book.Narrator == "" {
		book.Narrator = probe.Narrator
	}
	if book.Position <= 0 {
		book.Position, book.positionFromTitle = probe.Position, probe.positionFromTitle
	}
}

// fromAnotherBook is TaggedAsAnotherBook for a single-file book and firstFile,
// the file its folder is read by.
func fromAnotherBook(book *Book, firstFile string) bool {
	return len(book.SegmentFiles) <= 1 && TaggedAsAnotherBook(book.FilePath, firstFile)
}

// TaggedAsAnotherBook reports that firstFile, the first audio file of file's
// folder, is tagged with a different album than file. The title and series read
// from firstFile, and the folder's name, then say nothing about file's book:
// "95.mp3" in an author's folder took the series of the author's first book, and
// the author's name as its title. Without two album tags to compare it is false.
func TaggedAsAnotherBook(file, firstFile string) bool {
	if firstFile == file {
		return false
	}
	own, other := quickReadAlbum(file), quickReadAlbum(firstFile)
	return own != "" && other != "" && util.NormalizeString(own) != util.NormalizeString(other)
}

// sharedDirectoryMetadata is the metadata of a book whose folder
// holds other books too, read from the book's own files. The folder names none
// of them, and its first file is usually another book's.
//
// The title is the one its files' title tags agree on once chapter markers are
// stripped, else the album they agree on, else empty: the caller then reads it
// off the file name.
func sharedDirectoryMetadata(book *Book) *metadata.AssembledMetadata {
	files := book.SegmentFiles
	if len(files) == 0 {
		files = []string{book.FilePath}
	}
	bm := &metadata.AssembledMetadata{FileCount: len(files), TitleSource: metadata.TitleSourceUnknown}
	first, title, album := metadata.AgreedFileTags(files)
	if first == nil {
		return bm
	}
	switch {
	case title != "":
		bm.Title, bm.TitleSource = title, metadata.TitleSourceTagAgreed
	case album != "":
		bm.Title, bm.TitleSource = album, metadata.TitleSourceTagAgreed
	}
	if first.Artist != "" {
		bm.Authors = []string{first.Artist}
	}
	bm.Narrator, bm.Language, bm.Publisher = first.Narrator, first.Language, first.Publisher
	bm.Description = first.BookDescription()
	bm.SeriesName, bm.SeriesPosition = first.SeriesApartFrom(bm.Title)
	return bm
}
