// file: internal/metadata/assemble.go
// guid: 1b2c3d4e-5f6a-7b8c-9d0e-1f2a3b4c5d6e

package metadata

import (
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/audioext"
	"github.com/falkcorp/audiobook-organizer/internal/chaptershape"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/titleutil"
)

// AssembledMetadata is the combined, priority-resolved metadata for an audiobook.
type AssembledMetadata struct {
	Title          string
	Authors        []string
	SeriesName     string
	SeriesPosition int
	Narrator       string
	Year           int
	Genre          string
	Language       string
	Publisher      string
	Description    string // the file's own blurb (Metadata.BookDescription)
	ISBN13         string
	ISBN10         string
	FileCount      int
	TotalDuration  float64

	TitleSource  string
	AuthorSource string
	SeriesSource string
	// PositionTagged: SeriesPosition is from the first file's tag for the
	// number. Album is that file's album tag.
	PositionTagged bool
	Album          string
	NarratorSource string
}

// AssembleBookMetadataWith builds a BookMetadata from the folder path
// hierarchy plus the first file's tags. ev is the folder parse's person and
// series evidence (ExtractMetadataFromFolderWith); the scanner and the
// importer pass scanner.FolderNameEvidence.
func AssembleBookMetadataWith(dirPath, firstFilePath string, fileCount int, totalDuration float64, ev NameEvidence) (*AssembledMetadata, error) {
	assembleLog := logger.New("assemble")
	bm := &AssembledMetadata{
		FileCount:     fileCount,
		TotalDuration: totalDuration,
	}

	// A disc folder ("Dune/CD 2") names no work: the folder it belongs to does.
	workDir := dirPath
	if work, ok := chaptershape.PieceWorkFolder(dirPath); ok && !IsGenericDirName(filepath.Base(work)) {
		workDir = work
	}
	var tagMeta *Metadata
	belowSeries := false // the folder above the book is its series'
	if firstFilePath != "" && firstFilePath != dirPath {
		info, statErr := os.Stat(firstFilePath)
		if statErr == nil && !info.IsDir() {
			m, tagErr := ExtractMetadata(firstFilePath, nil)
			if tagErr == nil {
				if !m.onlyFolderName(firstFilePath) {
					tagMeta = &m
					above := m.Artist
					tagMeta.CheckWithLibrary(ev, firstFilePath)
					belowSeries = above != "" && m.Artist == ""
				}
			} else {
				assembleLog.Warn("tag extraction failed for %s: %v", firstFilePath, tagErr)
			}
		}
	}

	// The files say who wrote the book: a part of the folder name that is that
	// person, in either order ("Writer, Ann - ..."), is not its title.
	if tagMeta != nil {
		ev = ev.WithTagAuthors(splitMultipleAuthors(tagMeta.Artist))
	}
	fm, err := ExtractMetadataFromFolderWith(workDir, ev)
	if err != nil {
		assembleLog.Warn("folder parser error for %s: %v", dirPath, err)
		fm = &FolderMetadata{}
	}

	bm.Title, bm.TitleSource = resolveTitle(tagMeta, fm, firstFilePath, dirPath, config.AppConfig.SupportedExtensions)
	if belowSeries {
		fm.Authors = nil
	} else if tagMeta == nil || tagMeta.hasNoBookTags() {
		fm.Authors = slices.DeleteFunc(fm.Authors, ev.IsSeriesName)
	}
	bm.Authors, bm.AuthorSource = resolveAuthors(tagMeta, fm)
	if tagMeta == nil || tagMeta.hasNoBookTags() {
		whole := ev.titleOfSeriesFile
		if bm.TitleSource == TitleSourceFolder {
			whole = ev.titleOfSeriesFolder
		}
		if t := whole(bm.Title, workDir); t != "" {
			bm.Title, bm.TitleSource = t, TitleSourceFolder
		}
	}
	if bm.TitleSource == TitleSourceFolder && (bareNumberSegRe.MatchString(bm.Title) || anyPerson(bm.Authors, bm.Title)) {
		if t := albumBookTitle(dirPath, bm.Authors, fm.SeriesName, ev); t != "" {
			bm.Title, bm.TitleSource = t, TitleSourceTagAgreed
		}
	}
	var numbered NumberedFolder
	if tagMeta == nil || tagMeta.Series == "" || tagMeta.SeriesGuessed {
		numbered, _ = ReadNumberedFolder(workDir, bm.Authors)
	}
	if numbered.NumbersAlbumTitle(tagMeta, bm.Title) {
		bm.Title, bm.TitleSource = numbered.Title, TitleSourceFolder
	}
	if tagMeta != nil {
		tagMeta.Series, tagMeta.SeriesIndex = tagMeta.SeriesApartFrom(bm.Title)
	}
	bm.SeriesName, bm.SeriesPosition, bm.SeriesSource = resolveSeries(tagMeta, fm)
	if numbered.Series != "" {
		bm.SeriesName, bm.SeriesPosition, bm.SeriesSource = numbered.Series, numbered.Position, "folder.Series"
	}
	if bm.SeriesName != "" && bm.SeriesPosition == 0 {
		bm.SeriesPosition = fm.SeriesPosition
	}
	if namesBookRange(bm.Title) {
		bm.SeriesPosition = 0
	}
	if tagMeta != nil {
		bm.Album = tagMeta.Album
		bm.PositionTagged = tagMeta.SeriesIndexTagged && bm.SeriesPosition == tagMeta.SeriesIndex
	}
	bm.Narrator, bm.NarratorSource = resolveNarrator(tagMeta, fm)

	if tagMeta != nil && tagMeta.Year > 0 {
		bm.Year = tagMeta.Year
	}
	if tagMeta != nil {
		bm.Genre = tagMeta.Genre
		bm.Language = tagMeta.Language
		bm.Publisher = tagMeta.Publisher
		bm.Description = tagMeta.BookDescription()
		bm.ISBN13 = tagMeta.ISBN13
		bm.ISBN10 = tagMeta.ISBN10
	}

	assembleLog.Info(
		"%s → title=%q authors=%v series=%q pos=%d narrator=%q",
		dirPath, bm.Title, bm.Authors, bm.SeriesName, bm.SeriesPosition, bm.Narrator,
	)
	return bm, nil
}

// albumBookTitle is the book name in the album tag dirPath's files share, for a
// folder whose own name gave only a number or the author. It is "" when they
// share none, or when the album is no book's name either: a number, a disc or
// chapter marker, one of the authors, or the series.
func albumBookTitle(dirPath string, authors []string, series string, ev NameEvidence) string {
	_, _, album := AgreedFileTags(listAudioFiles(dirPath, config.AppConfig.SupportedExtensions))
	if rest, _, ok := chaptershape.DiscFolder(album); ok {
		album = rest
	}
	album = titleutil.StripChapterSuffix(album)
	if album == "" {
		return ""
	}
	b := ParseBookName(album, ev)
	title := b.Name
	if title == "" {
		title = b.Title
	}
	if IsUnsearchableTitle(title) || IsSectionHeadingTitle(title) || !bookNameLetterRe.MatchString(title) ||
		anyPerson(authors, title) || strings.EqualFold(title, strings.TrimSpace(series)) {
		return ""
	}
	return title
}

// agreedTagTitleSample bounds how many chapter files the CONS-17b agree-title
// discriminator reads. The iTunes twin (agreedStrippedTitle) can check every
// track for free — track names come from the library XML — but here each check
// is a real tag read off disk, so cap it. A disagreement almost always shows on
// the second file (chapter titles differ per chapter), and the loop early-exits
// the moment two disagree, so the common cost is 2 reads; only a genuinely
// agreeing multi-chapter book pays the full sample.
const agreedTagTitleSample = 5

// agreedChapterTitle implements the CONS-17b discriminator for the filesystem
// scanner: it returns the chapter-stripped tag title when EVERY sampled chapter
// in dirPath strips to the same non-empty title (e.g. "Aces Abroad - Part 1" …
// "- Part 14" all → "Aces Abroad"), and "" when they disagree (per-chapter names
// like "Big Finish Ident" / "Opening Credits"), letting the caller fall back to
// the folder name.
//
// multi reports whether dirPath actually holds more than one audio file; a
// single-file book has nothing to agree with, so the caller keeps trusting its
// tag title outright.
//
// This mirrors agreedStrippedTitle in internal/itunes/service/importer.go —
// keep the two in sync. Album-preference was rejected for this decision: album
// frequently equals the *series* name (see resolveSeries below), so preferring
// it would replace correct titles with series names.
func agreedChapterTitle(dirPath string, supportedExts []string) (agreed string, multi bool) {
	return agreedFilesTitle(listAudioFiles(dirPath, supportedExts))
}

// agreedFilesTitle is agreedChapterTitle over the files given.
func agreedFilesTitle(files []string) (agreed string, multi bool) {
	if len(files) < 2 {
		return "", false
	}
	if len(files) > agreedTagTitleSample {
		files = files[:agreedTagTitleSample]
	}
	for _, fp := range files {
		m, err := ExtractMetadata(fp, nil)
		if err != nil {
			return "", true // unreadable tag → can't establish agreement
		}
		s := titleutil.StripChapterSuffix(titleutil.StripChapterPrefix(strings.TrimSpace(m.Title)))
		if s == "" {
			return "", true
		}
		if agreed == "" {
			agreed = s
		} else if !strings.EqualFold(agreed, s) {
			return "", true // chapters disagree → not a book title
		}
	}
	return agreed, true
}

// AgreedChapterTitle exposes the CONS-17b agree-title discriminator for callers
// outside this package (e.g. the maintenance.title-repair op, which re-derives
// titles for books stored before CONS-17b shipped). It is a thin wrapper over
// the unexported agreedChapterTitle — the logic stays in one place.
func AgreedChapterTitle(dirPath string, supportedExts []string) (agreed string, multi bool) {
	return agreedChapterTitle(dirPath, supportedExts)
}

// AgreedFileTags reads the tags of one book's files, for a book whose folder
// holds other books too and so says nothing about it. first is the first
// file's tags (nil when they cannot be read). title is the chapter-stripped
// title the sampled files share (agreedChapterTitle's rule) and album the album
// tag they share; each is "" when they do not agree.
func AgreedFileTags(files []string) (first *Metadata, title, album string) {
	if len(files) == 0 {
		return nil, "", ""
	}
	if len(files) > agreedTagTitleSample {
		files = files[:agreedTagTitleSample]
	}
	for i, fp := range files {
		m, err := ExtractMetadata(fp, nil)
		if err != nil {
			return first, "", ""
		}
		if i == 0 {
			first, album = &m, strings.TrimSpace(m.Album)
		} else if !strings.EqualFold(album, strings.TrimSpace(m.Album)) {
			album = ""
		}
	}
	title, _ = agreedFilesTitle(files)
	return first, title, album
}

// The values AssembledMetadata.TitleSource takes. Callers that decide how far to
// trust a title compare against these, never against the literals.
const (
	// TitleSourceTag: the first file's title tag, taken because there was
	// nothing to disagree with it (one file) or no chapter check was possible.
	TitleSourceTag = "tag.Title"
	// TitleSourceTagAgreed: a title tag every chapter of the folder shares.
	TitleSourceTagAgreed = "tag.Title(agreed)"
	// TitleSourceFolder: the folder name's own parse.
	TitleSourceFolder = "folder.Title"
	// TitleSourceFilename: the first file's name stem.
	TitleSourceFilename = "filename"
	// TitleSourceUnknown: nothing produced a title.
	TitleSourceUnknown = "unknown"
)

// AuthorSourceTag is AssembledMetadata.AuthorSource for the artist tag.
const AuthorSourceTag = "tag.Artist"

// resolveTitle picks the book title. dirPath + supportedExts enable the CONS-17b
// all-chapters-agree check; pass an empty dirPath (or no exts) to skip it and
// trust a non-generic tag title outright (the pre-CONS-17b behaviour).
func resolveTitle(tag *Metadata, fm *FolderMetadata, firstFilePath, dirPath string, supportedExts []string) (string, string) {
	if tag != nil && tag.Title != "" {
		if !isGenericTitle(tag.Title) {
			// CONS-17b: a non-generic tag title on the FIRST chapter is only the
			// book's title if every chapter agrees on it. A per-chapter name that
			// merely dodges isGenericTitle (e.g. "Big Finish Ident") would
			// otherwise be adopted as the whole book's title.
			if dirPath == "" || len(supportedExts) == 0 {
				return tag.Title, TitleSourceTag
			}
			agreed, multi := agreedChapterTitle(dirPath, supportedExts)
			switch {
			case !multi:
				return tag.Title, TitleSourceTag // single-file book — nothing to disagree
			case agreed != "":
				return agreed, TitleSourceTagAgreed
			}
			logger.New("assemble").Debug(
				"tag title %q not shared by all chapters; trying folder parser", tag.Title)
		} else {
			logger.New("assemble").Debug("tag title %q looks generic; trying folder parser", tag.Title)
		}
	}
	if fm.Title != "" {
		return fm.Title, TitleSourceFolder
	}
	dirName := filepath.Base(firstFilePath)
	if dirName != "" && dirName != "." {
		dirName = strings.TrimSuffix(dirName, filepath.Ext(dirName))
		if !IsGenericPartFilename(dirName) {
			return dirName, TitleSourceFilename
		}
	}
	return "", TitleSourceUnknown
}

func isGenericTitle(title string) bool {
	lower := strings.ToLower(strings.TrimSpace(title))
	genericPrefixes := []string{
		"part ", "chapter ", "track ", "disc ", "disk ",
	}
	for _, pfx := range genericPrefixes {
		if strings.HasPrefix(lower, pfx) {
			return true
		}
	}
	// "CD 2", "3 of 12", "Disc 1 - 04": a place in the book, not its name.
	return IsChapterOnlyTitle(title) || IsGenericPartFilename(title+".mp3")
}

func resolveAuthors(tag *Metadata, fm *FolderMetadata) ([]string, string) {
	if tag != nil && tag.Artist != "" {
		authors := splitMultipleAuthors(tag.Artist)
		if len(authors) > 0 {
			return authors, AuthorSourceTag
		}
	}
	if len(fm.Authors) > 0 {
		return fm.Authors, "folder.Authors"
	}
	return nil, "unknown"
}

func resolveSeries(tag *Metadata, fm *FolderMetadata) (string, int, string) {
	if tag != nil {
		if tag.Series != "" {
			return tag.Series, tag.SeriesIndex, "tag.Series"
		}
		if tag.Album != "" && fm.SeriesName != "" && strings.EqualFold(tag.Album, fm.SeriesName) {
			return fm.SeriesName, fm.SeriesPosition, "folder.Series(album-confirmed)"
		}
	}
	if fm.SeriesName != "" {
		return fm.SeriesName, fm.SeriesPosition, "folder.Series"
	}
	return "", 0, "unknown"
}

func resolveNarrator(tag *Metadata, fm *FolderMetadata) (string, string) {
	if tag != nil && tag.Narrator != "" {
		return tag.Narrator, "tag.Narrator"
	}
	if fm.Narrator != "" {
		return fm.Narrator, "folder.Narrator"
	}
	if tag != nil && tag.Comments != "" {
		if n := extractNarratorFromComment(tag.Comments); n != "" {
			return n, "tag.Comment"
		}
	}
	return "", "unknown"
}

func extractNarratorFromComment(comment string) string {
	prefixes := []string{"narrator:", "read by:", "narrated by:", "reader:"}
	lower := strings.ToLower(comment)
	for _, pfx := range prefixes {
		if idx := strings.Index(lower, pfx); idx >= 0 {
			rest := strings.TrimSpace(comment[idx+len(pfx):])
			end := strings.IndexAny(rest, "\n\r,;")
			if end > 0 {
				return strings.TrimSpace(rest[:end])
			}
			return strings.TrimSpace(rest)
		}
	}
	return ""
}

// PrimaryAuthor returns the first author from the Authors slice, or empty string.
func (bm *AssembledMetadata) PrimaryAuthor() string {
	if len(bm.Authors) == 0 {
		return ""
	}
	return bm.Authors[0]
}

// listAudioFiles returns dirPath's audio files in stable alphabetical order
// (non-recursive). Shared by FindFirstAudioFile and the CONS-17b agree-title
// check so both see the same file set in the same order.
//
// dirPath is never a raw request string. Every caller supplies a path that has
// already crossed an allow-list barrier: importer.ImportFile passes
// filepath.Dir of the value returned by fileops.ValidateUserPath, the scanner
// passes a directory it discovered while walking a configured import root, and
// maintenance.title-repair passes filepath.Dir of a book FilePath already
// stored by one of those two. The sink itself is a read-only, non-recursive
// enumeration, and each e.Name() below is a single OS-supplied path element,
// so the joined results cannot reach outside dirPath either. CodeQL does not
// model those barriers, so suppress the false positive.
func listAudioFiles(dirPath string, supportedExts []string) []string {
	// CodeQL go/path-injection: verified false positive, DISMISSED via the
	// code-scanning API (source comments are not a suppression mechanism in
	// this repo — see the changelog fragment for the evidence). Every caller
	// reaches here past fileops.ValidateUserPath (internal/importer/service.go)
	// or walks the scanner's configured import roots; ReadDir is read-only and
	// non-recursive, and each entry name is a single path element, so the Join
	// below cannot escape dirPath. Caveat recorded: the allow-list is lexical
	// and does not resolve symlinks.
	entries, err := os.ReadDir(dirPath)
	if err != nil {
		return nil
	}

	extSet := make(map[string]bool, len(supportedExts))
	for _, e := range supportedExts {
		extSet[strings.ToLower(e)] = true
	}

	var audioFiles []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		ext := strings.ToLower(filepath.Ext(e.Name()))
		if extSet[ext] && !audioext.IsScratch(e.Name()) {
			audioFiles = append(audioFiles, filepath.Join(dirPath, e.Name()))
		}
	}

	sort.Strings(audioFiles)
	return audioFiles
}

// FindFirstAudioFile returns the alphabetically first audio file in dirPath.
func FindFirstAudioFile(dirPath string, supportedExts []string) string {
	audioFiles := listAudioFiles(dirPath, supportedExts)
	if len(audioFiles) == 0 {
		return ""
	}
	return audioFiles[0]
}
