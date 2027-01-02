// file: internal/metadata/metadata.go
// guid: 9d0e1f2a-3b4c-5d6e-7f8a-9b0c1d2e3f4a

package metadata

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/dhowden/tag"
	"github.com/falkcorp/audiobook-organizer/internal/authorname"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/personname"
	taglib "go.senan.xyz/taglib"
)

var yearPattern = regexp.MustCompile(`(\d{4})`)

// MetadataExtractor defines the interface for extracting metadata from files.
// Tests can swap a mock implementation via SetMetadataExtractor.
type MetadataExtractor interface {
	ExtractMetadata(filePath string) (Metadata, error)
}

// activeExtractor overrides the default implementation. Set by tests via SetMetadataExtractor.
var activeExtractor MetadataExtractor

// SetMetadataExtractor overrides the default metadata extractor for testing.
func SetMetadataExtractor(e MetadataExtractor) {
	activeExtractor = e
}

// Metadata holds audio file metadata
type Metadata struct {
	Title        string
	Artist       string
	AuthorSource string
	Album        string
	Genre        string
	Series       string
	SeriesIndex  int
	// NarratorFromComposer: no tag names the narrator, so Narrator is the
	// composer. See CheckWithLibrary.
	NarratorFromComposer bool `json:"-"`
	// untagged: the file has no tag about the book, only technical ones.
	untagged bool
	// SeriesIndexTagged: SeriesIndex is from a tag for the number, not read off
	// the album, the title or the file name.
	SeriesIndexTagged bool `json:"-"`
	// SeriesGuessed: the file has no series tag and names none in its comment.
	// Series was read off the album or title, so it can be the book's own title.
	SeriesGuessed bool `json:"-"`
	Comments      string
	Year          int
	// Track / disc position within a multi-file album. Captured so the scanner can
	// order chapters and group by album instead of by folder (the shattering bug).
	TrackNumber int
	TrackTotal  int
	DiscNumber  int
	DiscTotal   int
	// Grouping is the iTunes "Grouping" field (ID3 TIT1/GRP1, MP4 ©grp). It is the
	// authoritative box-set/anthology divider: a single Album that contains multiple
	// books carries a distinct Grouping per book. Kept distinct from Series.
	Grouping string
	// Extended fields (best-effort; may be empty)
	Narrator  string
	Language  string
	Publisher string
	ISBN10    string
	ISBN13    string
	// Custom organizer tags (read from embedded AUDIOBOOK_ORGANIZER_* tags)
	BookOrganizerID     string
	OrganizerTagVersion string
	ASIN                string
	// FileTagASIN is a plain ASIN / AUDIBLE_ASIN tag, as rippers write it. It
	// says which edition the file came from and is evidence for the search,
	// never the book's own ASIN (that is the AUDIOBOOK_ORGANIZER_ASIN tag).
	FileTagASIN   string
	OpenLibraryID string
	HardcoverID   string
	GoogleBooksID string
	Edition       string
	PrintYear     string
	// UsedFilenameFallback indicates filename parsing filled metadata gaps.
	UsedFilenameFallback bool
	// AllTags is the LOSSLESS capture of every tag the file carries (all ID3
	// frames + MP4 atoms + custom keys), normalized to strings. Binary blobs
	// (cover art APIC/covr/PIC) are excluded — covers are stored separately.
	// Named fields above are the fast/typed path; AllTags is the backstop so no
	// tag is ever lost and future features can mine any key without a schema change.
	AllTags map[string]string
}

type fieldCandidate struct {
	value  string
	source string
}

func pickFirstNonEmpty(candidates ...fieldCandidate) (string, string) {
	for _, candidate := range candidates {
		if trimmed := cleanTagValue(candidate.value); trimmed != "" {
			return trimmed, candidate.source
		}
	}
	return "", ""
}

func setFieldSource(sources map[string]string, field, source string) {
	if sources == nil || source == "" {
		return
	}
	sources[field] = source
}

func sourceOrUnknown(sources map[string]string, field string) string {
	if sources == nil {
		return "unset"
	}
	if value, ok := sources[field]; ok && value != "" {
		return value
	}
	return "unset"
}

// blankStart is how much of a file's front must be zeros for startsBlank.
const blankStart = 64 << 10

// startsBlank reports whether f begins with zeros, as a download whose first
// part never arrived does. A tag is never found in there, and TagLib searches it
// byte by byte for the first sound, for minutes on a large file.
func startsBlank(f io.ReaderAt) bool {
	buf := make([]byte, blankStart)
	if n, _ := f.ReadAt(buf, 0); n < len(buf) {
		return false
	}
	return len(bytes.Trim(buf, "\x00")) == 0
}

// ExtractMetadata reads metadata from audio files.
// If metaLog is nil, a default logger is used.
func ExtractMetadata(filePath string, metaLog logger.Logger) (Metadata, error) {
	if activeExtractor != nil {
		return activeExtractor.ExtractMetadata(filePath)
	}
	if metaLog == nil {
		metaLog = logger.New("metadata")
	}
	var metadata Metadata
	metaLog.Debug("extracting tags for %s", filePath)

	// Check if path is a directory — tag extraction only works on files
	info, err := os.Stat(filePath)
	if err != nil {
		return metadata, fmt.Errorf("error stat'ing path: %w", err)
	}
	if info.IsDir() {
		metaLog.Debug("%s is a directory, falling back to filename parsing", filePath)
		metadata = extractFromFilename(filePath)
		metadata.UsedFilenameFallback = true
		if metadata.SeriesIndex == 0 {
			metadata.SeriesIndex = DetectVolumeNumber(metadata.Title)
		}
		return metadata, nil
	}

	f, err := os.Open(filePath)
	if err != nil {
		return metadata, fmt.Errorf("error opening file: %w", err)
	}
	defer f.Close()

	m, err := tag.ReadFrom(f)
	if err != nil {
		// dhowden/tag choked on this file. Before giving up and falling
		// back to filename parsing, try TagLib — it understands more
		// variants (M4B with unusual atoms, certain DRM-scrubbed files,
		// Vorbis-with-non-standard-comment layouts) and we already link
		// its static libs for tag writing. TagLib's output is folded
		// into a Metadata via BuildMetadataFromTaglibMap so everything
		// downstream sees the same shape.
		metaLog.Debug("dhowden/tag failed for %s: %v; trying taglib fallback", filePath, err)
		if startsBlank(f) {
			metaLog.Debug("%s starts blank; not asking taglib", filePath)
		} else if tagMap, tlErr := readTagsWithTaglib(filePath); tlErr == nil && len(tagMap) > 0 {
			result := BuildMetadataFromTaglibMap(tagMap, filePath, metaLog)
			metaLog.Debug("taglib fallback succeeded for %s (%d keys)", filePath, len(tagMap))
			return result, nil
		} else if tlErr != nil {
			metaLog.Debug("taglib fallback also failed for %s: %v", filePath, tlErr)
		}
		metaLog.Debug("both parsers failed for %s; falling back to filename parsing", filePath)
		metadata = extractFromFilename(filePath)
		metadata.UsedFilenameFallback = true
		if metadata.SeriesIndex == 0 {
			metadata.SeriesIndex = DetectVolumeNumber(metadata.Title)
		}
		return metadata, nil
	}

	result := BuildMetadataFromTag(m, filePath, metaLog)
	return result, nil
}

// BuildMetadataFromTag extracts a Metadata struct from an already-parsed tag.Metadata.
// filePath is used only for filename-fallback logic and logging; the file is not re-opened.
// This is the shared builder used by both ExtractMetadata and ProcessFile (single-pass).
// If metaLog is nil, a default logger is used.
func BuildMetadataFromTag(m tag.Metadata, filePath string, metaLog logger.Logger) Metadata {
	if metaLog == nil {
		metaLog = logger.New("metadata")
	}
	var metadata Metadata
	fieldSources := map[string]string{}
	seriesIndexSource := ""
	fallbackUsed := false

	raw := m.Raw()
	if len(raw) > 0 {
		rawKeys := make([]string, 0, len(raw))
		for key := range raw {
			rawKeys = append(rawKeys, key)
		}
		sort.Strings(rawKeys)
		metaLog.Trace("raw tag keys for %s: %v", filePath, rawKeys)
	}

	albumValue, albumSource := pickFirstNonEmpty(
		fieldCandidate{value: m.Album(), source: "tag.Album"},
		fieldCandidate{value: getRawString(raw, "TALB", "\xa9alb", "©alb", "album"), source: "raw.album"},
	)
	metadata.Album = cleanTagValue(albumValue)
	if metadata.Album != "" {
		setFieldSource(fieldSources, "album", albumSource)
	}

	titleValue, titleSource := pickFirstNonEmpty(
		fieldCandidate{value: m.Title(), source: "tag.Title"},
		fieldCandidate{value: getRawString(raw, "\xa9nam", "©nam", "title", "TIT2"), source: "raw.title"},
		fieldCandidate{value: metadata.Album, source: "album"},
	)
	metadata.Title = cleanTagValue(titleValue)
	if metadata.Title != "" {
		setFieldSource(fieldSources, "title", titleSource)
	} else {
		metadata.Title = strings.TrimSuffix(filepath.Base(filePath), filepath.Ext(filePath))
		setFieldSource(fieldSources, "title", "filename default (basename)")
	}

	composerValue, composerSource := pickFirstNonEmpty(
		fieldCandidate{value: m.Composer(), source: "tag.Composer"},
		fieldCandidate{value: getRawString(raw, "TCOM", "\xa9wrt", "composer"), source: "raw.composer"},
	)
	albumArtistValue, albumArtistSource := pickFirstNonEmpty(
		fieldCandidate{value: m.AlbumArtist(), source: "tag.AlbumArtist"},
		fieldCandidate{value: getRawString(raw, "TPE2", "ALBUMARTIST", "AlbumArtist", "album_artist", "aART"), source: "raw.album_artist"},
	)
	artistValue, artistSource := pickFirstNonEmpty(
		fieldCandidate{value: m.Artist(), source: "tag.Artist"},
		fieldCandidate{value: getRawString(raw, "TPE1", "artist", "\xa9ART", "©ART"), source: "raw.artist"},
	)
	// Narrator precedence, shared with BuildMetadataFromTaglibMap: the explicit
	// NARRATOR tag (and its TXXX / ©nrt forms) first, then PERFORMER, then
	// READER. The write-back map writes the narrator to both NARRATOR and
	// PERFORMER; when they differ the explicit tag wins in both readers.
	narratorValue, narratorSource := pickFirstNonEmpty(
		fieldCandidate{value: getRawString(raw, "NARRATOR", "Narrator", "TXXX:NARRATOR", "TXXX:Narrator", "©nrt", "\xa9nrt"), source: "raw.narrator"},
		fieldCandidate{value: getRawString(raw, "PERFORMER", "Performer", "TXXX:PERFORMER", "TXXX:Performer"), source: "raw.performer"},
		fieldCandidate{value: getRawString(raw, "READER", "Reader", "TXXX:READER", "TXXX:Reader"), source: "raw.reader"},
		fieldCandidate{value: taggedReader(getRawString(raw, "NARRATEDBY", "TXXX:NARRATEDBY", "NARRATED BY", "NARRATED_BY")), source: "raw.narratedby"},
	)
	if n := personCredits(&albumArtistValue, &artistValue, &composerValue); narratorValue == "" && n != "" {
		narratorValue, narratorSource = n, "read-by credit"
	}
	// Priority: album_artist > artist > composer. ALBUMARTIST is the author
	// (owner decision 2026-09-14). There is no guard for an ALBUMARTIST that holds the
	// narrator. The only code that ever wrote the narrator there was da064ef4c,
	// and its fix c81b39801 landed in the same push (adjacent on main, same
	// committer time, every release tag contains both), so no deployed build
	// wrote that state. A guard cannot tell it apart from an author narrating
	// their own book (ALBUMARTIST = NARRATOR = author, ARTIST = co-author), and
	// dropped the real author in that case.
	// Composer is used as fallback only — in audiobooks, composer typically
	// contains the narrator, not the author.
	if albumArtistValue != "" {
		metadata.Artist = cleanTagValue(albumArtistValue)
		if metadata.Artist != "" {
			setFieldSource(fieldSources, "author", albumArtistSource+" (album_artist)")
		}
	} else if artistValue != "" {
		metadata.Artist = cleanTagValue(artistValue)
		if metadata.Artist != "" {
			setFieldSource(fieldSources, "author", artistSource)
		}
	} else if composerValue != "" {
		// Composer as last resort — in audiobooks this is often the narrator
		metadata.Artist = cleanTagValue(composerValue)
		setFieldSource(fieldSources, "author", composerSource+" (composer fallback)")
	}

	genreValue, genreSource := pickFirstNonEmpty(
		fieldCandidate{value: m.Genre(), source: "tag.Genre"},
		fieldCandidate{value: getRawString(raw, "TCON", "genre", "\xa9gen", "©gen"), source: "raw.genre"},
	)
	metadata.Genre = cleanTagValue(genreValue)
	if metadata.Genre != "" {
		setFieldSource(fieldSources, "genre", genreSource)
	}

	metadata.Narrator = cleanTagValue(narratorValue)
	if metadata.Narrator != "" {
		setFieldSource(fieldSources, "narrator", narratorSource)
	}

	languageValue, languageSource := pickFirstNonEmpty(
		fieldCandidate{value: getRawString(raw, "TLAN", "LANGUAGE"), source: "raw.language"},
	)
	metadata.Language = cleanTagValue(languageValue)
	if metadata.Language != "" {
		setFieldSource(fieldSources, "language", languageSource)
	}

	publisherValue, publisherSource := pickFirstNonEmpty(
		fieldCandidate{value: getRawString(raw, "TPUB", "publisher", "PUBLISHER", "LABEL", "©pub", "\xa9pub"), source: "raw.publisher"},
	)
	metadata.Publisher = cleanTagValue(publisherValue)
	if metadata.Publisher != "" {
		setFieldSource(fieldSources, "publisher", publisherSource)
	}

	commentValue, commentSource := pickFirstNonEmpty(
		fieldCandidate{value: getRawString(raw, "DESCRIPTION", "description"), source: "raw.description"},
		fieldCandidate{value: m.Comment(), source: "tag.Comment"},
		fieldCandidate{value: getRawString(raw, "COMM", "comment", "©cmt", "\xa9cmt"), source: "raw.comment"},
	)
	metadata.Comments = cleanTagValue(commentValue)
	if metadata.Comments != "" {
		setFieldSource(fieldSources, "comment", commentSource)
	}

	metadata.Year = m.Year()
	yearSource := "tag.Year"
	if metadata.Year == 0 {
		yearSource = ""
		if yearStr := getRawString(raw, "TDRC", "TYER", "TDOR", "©day", "\xa9day"); yearStr != "" {
			if parsedYear, convErr := strconv.Atoi(extractYearDigits(yearStr)); convErr == nil {
				metadata.Year = parsedYear
				yearSource = "raw.year"
			}
		}
	}
	if metadata.Year != 0 && yearSource != "" {
		setFieldSource(fieldSources, "year", yearSource)
	}

	// Track / disc position — the dhowden tag interface exposes these directly;
	// fall back to raw frames for parsers that don't. Both "N" and "N/Total"
	// forms are handled by parseSlashPair.
	metadata.TrackNumber, metadata.TrackTotal = m.Track()
	if metadata.TrackNumber == 0 {
		if n, total := parseSlashPair(getRawString(raw, trackTagKeys...)); n != 0 {
			metadata.TrackNumber, metadata.TrackTotal = n, total
		}
	}
	metadata.DiscNumber, metadata.DiscTotal = m.Disc()
	if metadata.DiscNumber == 0 {
		if n, total := parseSlashPair(getRawString(raw, discTagKeys...)); n != 0 {
			metadata.DiscNumber, metadata.DiscTotal = n, total
		}
	}
	if metadata.TrackNumber != 0 {
		setFieldSource(fieldSources, "track", "tag.Track")
	}

	// Grouping (box-set/anthology divider): ID3 TIT1/GRP1, MP4 ©grp.
	metadata.Grouping = cleanTagValue(getRawString(raw, "TIT1", "GRP1", "©grp", "\xa9grp", "grouping", "GROUPING"))

	// Lossless capture of every tag the file carries (sans binary/artwork).
	metadata.AllTags = collectAllTags(raw)

	seriesValue, seriesSource := pickFirstNonEmpty(
		fieldCandidate{value: getRawString(raw, "TXXX:SERIES", "SERIES", "SERIES_NAME", "SERIESNAME", "MVNM", "GRP1", "TGID", "©grp", "\xa9grp"), source: "raw.series"},
	)

	// Read series index from custom tags (SERIES_INDEX, MVIN)
	if seriesIdxStr := getRawString(raw, "SERIES_INDEX", "MVIN", "TXXX:SERIES_INDEX"); seriesIdxStr != "" {
		if idx, err := strconv.Atoi(strings.TrimSpace(seriesIdxStr)); err == nil && idx > 0 {
			metadata.SeriesIndex, metadata.SeriesIndexTagged = idx, true
			seriesIndexSource = "raw.series_index"
			setFieldSource(fieldSources, "series_index", seriesIndexSource)
		}
	}
	// Other rippers write the number to PART. Without a series tag it may count
	// the parts of the book.
	if getRawString(raw, "SERIES", "TXXX:SERIES") != "" && metadata.SeriesIndex == 0 && !metadata.namesASetOfBooks() {
		if idx, ok := partNumber(getRawString(raw, "PART", "TXXX:PART", "SERIES-PART", "TXXX:SERIES-PART")); ok {
			metadata.SeriesIndex, metadata.SeriesIndexTagged = idx, true
			seriesIndexSource = "raw.part"
			setFieldSource(fieldSources, "series_index", seriesIndexSource)
		}
	}
	metadata.Series = cleanTagValue(seriesValue)
	if metadata.Series != "" {
		setFieldSource(fieldSources, "series", seriesSource)
	}
	albumSeries, albumPosition, albumNumbered := numberedAlbum(metadata.Album)
	if metadata.Series == "" && albumNumbered {
		if metadata.Series = albumSeries; albumSeries != "" {
			seriesSource = "album-suffix"
			setFieldSource(fieldSources, "series", seriesSource)
		}
	} else if metadata.Series == "" && strings.Contains(metadata.Album, " - ") {
		parts := strings.Split(metadata.Album, " - ")
		if len(parts) > 1 {
			metadata.Series = strings.TrimSpace(parts[0])
			seriesSource = "album-prefix"
			setFieldSource(fieldSources, "series", seriesSource)
		}
	}
	if metadata.Series == "" && metadata.Comments != "" {
		if extracted := extractSeriesFromComments(metadata.Comments); extracted != "" {
			metadata.Series = extracted
			seriesSource = "comment-extraction"
			setFieldSource(fieldSources, "series", seriesSource)
		}
	}
	if metadata.Series == "" && !albumNumbered {
		if series, idx := extractSeriesFromVolumeString(metadata.Album); series != "" {
			metadata.Series = series
			seriesSource = "album-volume"
			setFieldSource(fieldSources, "series", seriesSource)
			if metadata.SeriesIndex == 0 && idx > 0 {
				metadata.SeriesIndex = idx
				seriesIndexSource = "album-volume"
			}
		}
	}
	_, _, titleNumbered := numberedAlbum(metadata.Title)
	if metadata.Series == "" && !titleNumbered {
		if series, idx := extractSeriesFromVolumeString(metadata.Title); series != "" {
			metadata.Series = series
			seriesSource = "title-volume"
			setFieldSource(fieldSources, "series", seriesSource)
			if metadata.SeriesIndex == 0 && idx > 0 {
				metadata.SeriesIndex = idx
				seriesIndexSource = "title-volume"
			}
		}
	}
	if metadata.Series == "" && !albumNumbered && !titleNumbered {
		if metadata.Album != "" {
			metadata.Series = metadata.Album
			seriesSource = "album fallback"
			setFieldSource(fieldSources, "series", seriesSource)
		} else if metadata.Title != "" {
			metadata.Series = metadata.Title
			seriesSource = "title fallback"
			setFieldSource(fieldSources, "series", seriesSource)
		}
	}
	metadata.SeriesGuessed = (metadata.Series != "" || albumNumbered || titleNumbered) && seriesSource != "raw.series" && seriesSource != "comment-extraction"
	if metadata.SeriesGuessed {
		name, position := guessedSeriesName(metadata.Series)
		if metadata.Series = name; metadata.SeriesIndex == 0 && position > 0 {
			metadata.SeriesIndex, seriesIndexSource = position, seriesSource
		}
	}
	if metadata.SeriesGuessed && NamesNoSeries(metadata.Series) {
		metadata.Series = "" // still guessed: the file has no series tag
		delete(fieldSources, "series")
	}

	if metadata.SeriesIndex == 0 && albumPosition > 0 {
		metadata.SeriesIndex, seriesIndexSource = albumPosition, "album"
	}
	if metadata.SeriesIndex == 0 {
		metadata.SeriesIndex = DetectVolumeNumber(metadata.Title)
		if metadata.SeriesIndex > 0 {
			seriesIndexSource = "title"
		}
	}
	if metadata.SeriesIndex == 0 {
		if idx := DetectVolumeNumber(metadata.Album); idx > 0 {
			metadata.SeriesIndex = idx
			seriesIndexSource = "album"
		}
	}
	if metadata.SeriesIndex == 0 && metadata.Comments != "" {
		if idx := proseVolumeNumber(metadata.Comments); idx > 0 {
			metadata.SeriesIndex = idx
			seriesIndexSource = "comment"
		}
	}

	if metadata.Narrator == "" {
		if n, fromComposer := metadata.creditedNarrator(cleanTagValue(artistValue), cleanTagValue(composerValue)); n != "" {
			metadata.Narrator, metadata.NarratorFromComposer = n, fromComposer
			source := artistSource
			if fromComposer {
				source = composerSource
			}
			setFieldSource(fieldSources, "narrator", source)
		}
	}

	// The file's name is read for a book without a narrator tag, and may hold the
	// series number as well. A composer that fills the gap does not change that.
	if metadata.Title == "" || metadata.Artist == "" || metadata.Narrator == "" || metadata.NarratorFromComposer || metadata.Series == "" {
		fallback := extractFromFilename(filePath)
		fallbackUsed = true
		if metadata.Title == "" && fallback.Title != "" {
			metadata.Title = fallback.Title
			setFieldSource(fieldSources, "title", "filename pattern")
		}
		if metadata.Artist == "" && fallback.Artist != "" {
			metadata.Artist = fallback.Artist
			setFieldSource(fieldSources, "author", "filename pattern")
		}
		if metadata.Narrator == "" && fallback.Narrator != "" {
			metadata.Narrator = fallback.Narrator
			setFieldSource(fieldSources, "narrator", "filename pattern")
		}
		if _, number := volumeOnly(fallback.Series); metadata.Series == "" && fallback.Series != "" && !number &&
			!(albumNumbered && strings.EqualFold(fallback.Series, metadata.Artist)) {
			metadata.Series, metadata.SeriesGuessed = fallback.Series, true
			setFieldSource(fieldSources, "series", "filename pattern")
		}
		if metadata.SeriesIndex == 0 && fallback.SeriesIndex > 0 {
			metadata.SeriesIndex = fallback.SeriesIndex
			seriesIndexSource = "filename pattern"
		}
	} else if metadata.SeriesIndex == 0 {
		if metadata.SeriesIndex = fileVolume(filePath); metadata.SeriesIndex > 0 {
			seriesIndexSource = "filename pattern"
		}
	}

	if metadata.Narrator == "" || metadata.NarratorFromComposer {
		if n := narratorInNames(filePath); n != "" {
			metadata.Narrator, metadata.NarratorFromComposer = n, false
			setFieldSource(fieldSources, "narrator", "file or folder name")
		}
	}

	if metadata.ISBN13 == "" {
		isbn13Value, isbn13Source := pickFirstNonEmpty(
			fieldCandidate{value: getRawString(raw, "TXXX:ISBN13", "TXXX:ISBN", "ISBN13", "ISBN"), source: "raw.isbn13"},
		)
		metadata.ISBN13 = cleanTagValue(isbn13Value)
		if metadata.ISBN13 != "" {
			setFieldSource(fieldSources, "isbn13", isbn13Source)
		}
	}
	if metadata.ISBN10 == "" {
		isbn10Value, isbn10Source := pickFirstNonEmpty(
			fieldCandidate{value: getRawString(raw, "TXXX:ISBN10", "ISBN10"), source: "raw.isbn10"},
		)
		metadata.ISBN10 = cleanTagValue(isbn10Value)
		if metadata.ISBN10 != "" {
			setFieldSource(fieldSources, "isbn10", isbn10Source)
		}
	}

	// Read custom AUDIOBOOK_ORGANIZER_* tags (TXXX frames for MP3, plain keys for FLAC/M4B)
	metadata.BookOrganizerID = cleanTagValue(getRawString(raw, "TXXX:"+TagBookID, TagBookID))
	metadata.OrganizerTagVersion = cleanTagValue(getRawString(raw, "TXXX:"+TagVersion, TagVersion))
	metadata.ASIN = cleanTagValue(getRawString(raw, "TXXX:"+TagASIN, TagASIN))
	metadata.FileTagASIN, _ = CanonicalASIN(cleanTagValue(getRawString(raw, "TXXX:ASIN", "ASIN", "TXXX:AUDIBLE_ASIN", "AUDIBLE_ASIN")))
	metadata.OpenLibraryID = cleanTagValue(getRawString(raw, "TXXX:"+TagOpenLibrary, TagOpenLibrary))
	metadata.HardcoverID = cleanTagValue(getRawString(raw, "TXXX:"+TagHardcover, TagHardcover))
	metadata.GoogleBooksID = cleanTagValue(getRawString(raw, "TXXX:"+TagGoogleBooks, TagGoogleBooks))
	metadata.Edition = cleanTagValue(getRawString(raw, "TXXX:"+TagEdition, TagEdition))
	metadata.PrintYear = cleanTagValue(getRawString(raw, "TXXX:"+TagPrintYear, TagPrintYear))
	metadata.AuthorSource = sourceOrUnknown(fieldSources, "author")

	if seriesIndexSource == "" && metadata.SeriesIndex > 0 {
		seriesIndexSource = "detected"
	}
	if fallbackUsed {
		metaLog.Trace("filename fallback filled gaps for %s", filePath)
	}
	metadata.UsedFilenameFallback = fallbackUsed
	metadata.untagged = onlyTechnicalTags(raw)
	metadata.readUntagged(filePath)
	metadata.dropSetNumber()
	metaLog.Trace(
		"sources for %s | title=%s | author=%s | series=%s | series_index=%s | narrator=%s | album=%s | publisher=%s | language=%s",
		filePath,
		sourceOrUnknown(fieldSources, "title"),
		sourceOrUnknown(fieldSources, "author"),
		sourceOrUnknown(fieldSources, "series"),
		seriesIndexSource,
		sourceOrUnknown(fieldSources, "narrator"),
		sourceOrUnknown(fieldSources, "album"),
		sourceOrUnknown(fieldSources, "publisher"),
		sourceOrUnknown(fieldSources, "language"),
	)

	metaLog.Debug("extracted for %s (title=%q author=%q series=%q position=%d)", filePath, metadata.Title, metadata.Artist, metadata.Series, metadata.SeriesIndex)
	return metadata
}

// LeadingNumberIsCount reports whether a name split on spaces starts with a
// position out of a count ("183 of 301"), not a track number followed by a
// title ("01 Title"). The leading-number strips in extractFromFilename and
// the scanner's extractInfoFromPath dropped the number from "183 of 301" and
// left the title "of 301" -- 299 Shadow's Edge fragments were re-titled so
// by the 2026-10-06 nightly scan. Kept whole, the name reaches the
// chapter-only checks (ChapterTitleFromDirectory), which know a counted part.
func LeadingNumberIsCount(fields []string) bool {
	return len(fields) > 2 && strings.EqualFold(fields[1], "of") && isAllDigits(fields[0]) && isAllDigits(fields[2])
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func cleanTagValue(value string) string {
	// Strip null bytes and other control characters that appear in some M4B tags
	cleaned := strings.Map(func(r rune) rune {
		if r < 0x20 && r != '\n' && r != '\r' && r != '\t' {
			return -1
		}
		return r
	}, value)
	return strings.TrimSpace(cleaned)
}

// binaryTagKeyRe matches tag keys that hold embedded artwork / binary blobs,
// which must NOT be copied into the lossless AllTags map (they're megabytes and
// covers are stored separately).
var binaryTagKeyRe = regexp.MustCompile(`(?i)^(APIC|PIC|covr|©cov|METADATA_BLOCK_PICTURE|COVERART)`)

// collectAllTags flattens a dhowden raw tag map into a lossless string→string map,
// normalizing each value and skipping binary/picture frames and empty values.
func collectAllTags(raw map[string]any) map[string]string {
	if len(raw) == 0 {
		return nil
	}
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		if binaryTagKeyRe.MatchString(k) {
			continue
		}
		if _, isPic := v.(*tag.Picture); isPic {
			continue
		}
		if _, isBytes := v.([]byte); isBytes {
			continue
		}
		if s := strings.TrimSpace(normalizeRawTagValue(v)); s != "" {
			out[k] = s
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// parseSlashPair parses an iTunes/ID3 track-or-disc value of the form "N" or
// "N/Total" (e.g. "15", "15/47") into (number, total). Returns (0, 0) when the
// leading component is not a positive integer.
func parseSlashPair(s string) (number, total int) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, 0
	}
	parts := strings.SplitN(s, "/", 2)
	n, err := strconv.Atoi(strings.TrimSpace(parts[0]))
	if err != nil || n <= 0 {
		return 0, 0
	}
	if len(parts) == 2 {
		if t, err := strconv.Atoi(strings.TrimSpace(parts[1])); err == nil && t > 0 {
			total = t
		}
	}
	return n, total
}

// trackTagKeys / discTagKeys are the raw-frame aliases a track or disc position
// is read from when the parser's own accessor has nothing. Shared by the capture
// path above and TrackDiscFromTags so the two can never disagree on which keys
// carry a position.
var (
	trackTagKeys = []string{"TRCK", "TRK", "trkn", "track", "tracknumber", "TRACKNUMBER"}
	discTagKeys  = []string{"TPOS", "TPA", "disk", "disc", "discnumber", "DISCNUMBER"}
)

// TrackDiscFromTags reads the track and disc position out of an already-captured
// lossless tag map (BookFile.RawTags / Metadata.AllTags) without touching the
// file. Keys match case-insensitively, since RawTags keys are spelled by whichever
// extractor wrote them. A zero track means the map carries no usable track number.
func TrackDiscFromTags(tags map[string]string) (track, trackTotal, disc, discTotal int) {
	if len(tags) == 0 {
		return 0, 0, 0, 0
	}
	raw := make(map[string]any, len(tags))
	for k, v := range tags {
		raw[k] = v
	}
	track, trackTotal = parseSlashPair(getRawString(raw, trackTagKeys...))
	disc, discTotal = parseSlashPair(getRawString(raw, discTagKeys...))
	return track, trackTotal, disc, discTotal
}

func getRawString(raw map[string]any, keys ...string) string {
	if raw == nil {
		return ""
	}
	for _, key := range keys {
		if value, ok := raw[key]; ok {
			if normalized := normalizeRawTagValue(value); normalized != "" {
				return normalized
			}
		}
		for actualKey, actualValue := range raw {
			if strings.EqualFold(actualKey, key) {
				if normalized := normalizeRawTagValue(actualValue); normalized != "" {
					return normalized
				}
			}
			if comm, ok := actualValue.(*tag.Comm); ok {
				if strings.EqualFold(comm.Description, key) {
					if normalized := cleanTagValue(comm.Text); normalized != "" {
						return normalized
					}
				}
			}
			if comm, ok := actualValue.(tag.Comm); ok {
				if strings.EqualFold(comm.Description, key) {
					if normalized := cleanTagValue(comm.Text); normalized != "" {
						return normalized
					}
				}
			}
		}
	}
	return ""
}

// normalizeRawTagValue renders a raw tag value as a trimmed string.
//
// It cleans with cleanTagValue rather than strings.TrimSpace. MP4 freeform
// ("reverse-DNS") atoms carry a four-byte data header that leaks into the value,
// so SERIES_INDEX reads back as "\x00\x00\x00\x004", not "4". TrimSpace does not
// strip NUL, and every caller that then did its own strconv.Atoi got an error and
// silently kept the zero value.
//
// That is what made series_index rewrite files forever: the write landed, the
// read produced 0, the comparison saw "missing", and the next run wrote again.
// Fields that happened to run their result through cleanTagValue afterwards
// (title, publisher, series) were unaffected, which is why only the numeric
// fields — parsed straight from this string — were broken. Cleaning here fixes
// every consumer at once instead of adding a second sanitising step per caller.
func normalizeRawTagValue(value any) string {
	switch typed := value.(type) {
	case string:
		return cleanTagValue(typed)
	case []string:
		for _, s := range typed {
			if trimmed := cleanTagValue(s); trimmed != "" && !looksLikeReleaseGroupTag(trimmed) {
				return trimmed
			}
		}
		for _, s := range typed {
			if trimmed := cleanTagValue(s); trimmed != "" {
				return trimmed
			}
		}
	case []byte:
		if s := cleanTagValue(string(typed)); s != "" {
			return s
		}
	case *tag.Comm:
		if typed != nil {
			if s := cleanTagValue(typed.Text); s != "" {
				return s
			}
		}
	case tag.Comm:
		if s := cleanTagValue(typed.Text); s != "" {
			return s
		}
	default:
		if s := cleanTagValue(fmt.Sprint(typed)); s != "" && s != "<nil>" {
			return s
		}
	}
	return ""
}

func extractSeriesFromComments(comment string) string {
	seriesMatches := []string{"Series:", "Series :", "Part of:"}
	for _, marker := range seriesMatches {
		if strings.Contains(comment, marker) {
			parts := strings.Split(comment, marker)
			if len(parts) > 1 {
				section := strings.TrimSpace(parts[1])
				end := strings.IndexAny(section, "\n\r.,;")
				if end > 0 {
					return section[:end]
				}
				return section
			}
		}
	}
	return ""
}

func looksLikeReleaseGroupTag(value string) bool {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return false
	}
	if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") && len(trimmed) > 2 {
		return true
	}
	return false
}

func extractYearDigits(value string) string {
	if match := yearPattern.FindStringSubmatch(value); len(match) > 1 {
		return match[1]
	}
	return value
}

// extractFromFilename tries to extract metadata from filename when tags are unavailable
func extractFromFilename(filePath string) (metadata Metadata) {
	// Every one of the tails below -- the placeholder guard, the directory
	// fallback, the second guard over what the directory produced, and the
	// series-index derivation -- has to run no matter which parse branch
	// produced the result. It used to sit at the bottom of the function, which
	// meant the underscore branch's early `return metadata` skipped all four:
	// "Mort_Unknown Author" was recorded with Artist="Unknown Author", the exact
	// laundering the guard exists to stop. Deferring it is the structural fix --
	// a future branch that returns early cannot miss it either. The same
	// argument as the defer in internal/scanner -- though NOT the same shape:
	// scanner's defer carries only the placeholder clear, while this one carries
	// four things, and scanner's underscore branch still returns early past its
	// own directory fallback. The two packages do not agree here; see
	// todo.d/20260901_metadata_scanner_filename_parsers_still_diverge.md.
	defer func() {
		// A file named only by its chapter number ("Eldest/98.mp3") has no
		// title in its name: take the folder's name as the title, and the
		// author from the folder above it. See ChapterTitleFromDirectory.
		// aboveTitle: see the same variable in internal/scanner.
		authorProbe, aboveTitle := filePath, ""
		if dirTitle, titleDir, ok := ChapterTitleFromDirectory(filePath, metadata.Title); ok {
			metadata.Title = dirTitle
			authorProbe, aboveTitle = titleDir, dirTitle
		} else if ParentIsTitleFolder(filePath, metadata.Title) {
			// "<author>/<title>/<title>.ext": the parent is the TITLE, so the
			// author is read from the folder above it.
			authorProbe, aboveTitle = filepath.Dir(filePath), metadata.Title
		}

		// The organizer names an authorless book "<title> - Unknown Author.ext", so
		// the parse above happily hands back the placeholder as the author. Recording
		// it launders the system's own "we could not determine this" into a value
		// indistinguishable from a real author, and the AI nomination gate then skips
		// the book forever. Cleared HERE, before the directory fallback, so a book at
		// ".../Terry Pratchett/Mort - Unknown Author.mp3" still recovers the real
		// author from its directory instead of being left blank.
		// A decorated placeholder ("Unknown Author (Unabridged)") is still the
		// placeholder.
		if authorname.IsPlaceholderDecorated(metadata.Artist) {
			metadata.Artist = ""
		}

		// If we still don't have an artist, try to get from parent directory
		if metadata.Artist == "" {
			metadata.Artist = authorname.ExtractAuthorAboveTitle(authorProbe, aboveTitle)
		}

		// And the directory itself is usually literally "Unknown Author".
		// A decorated placeholder ("Unknown Author (Unabridged)") is still the
		// placeholder.
		if authorname.IsPlaceholderDecorated(metadata.Artist) {
			metadata.Artist = ""
		}

		if metadata.SeriesIndex == 0 {
			metadata.SeriesIndex = DetectVolumeNumber(metadata.Title)
		}
	}()

	filename := filepath.Base(filePath)
	// Remove extension
	filename = strings.TrimSuffix(filename, filepath.Ext(filename))

	// Remove leading track/chapter/disc prefixes
	// "Track 01 - Title", "Track01 - Title"
	trackWordRe := regexp.MustCompile(`(?i)^[Tt]rack\s*\d+\s*[-–._]\s*`)
	filename = trackWordRe.ReplaceAllString(filename, "")
	// "Disc 1 - Title", "Disc01 - Title"
	discWordRe := regexp.MustCompile(`(?i)^[Dd]is[ck]\s*\d+\s*[-–._]\s*`)
	filename = discWordRe.ReplaceAllString(filename, "")
	// "01 - Title", "01. Title", "001-Title"
	numDashRe := regexp.MustCompile(`^\d{1,3}\s*[-–._]\s*`)
	filename = numDashRe.ReplaceAllString(filename, "")
	// "01 Title" (bare number prefix) -- but not "183 of 301", whose number
	// is a position out of a count (LeadingNumberIsCount).
	parts := strings.Split(filename, " ")
	if len(parts) > 1 && !LeadingNumberIsCount(parts) {
		if _, err := strconv.Atoi(parts[0]); err == nil {
			filename = strings.Join(parts[1:], " ")
		}
	}
	filename = strings.TrimSpace(filename)

	// Remove chapter info from end (e.g., "Title-10 Chapter 10" -> "Title")
	re := regexp.MustCompile(`(?i)[-_]\d+\s+Chapter\s+\d+$`)
	filename = re.ReplaceAllString(filename, "")

	// Try underscore separator first (for Author_Title patterns)
	if strings.Contains(filename, "_") && !strings.Contains(filename, " - ") {
		parts := strings.SplitN(filename, "_", 2)
		if len(parts) == 2 {
			left := strings.TrimSpace(parts[0])
			right := strings.TrimSpace(parts[1])
			// Same shared decision as the " - " path below -- and this copy had
			// no tiebreak of its own at all, so it refused every both-sides-
			// plausible pair outright.
			if title, artist, ok := personname.ChooseAuthorSide(left, right, personname.RefuseOnTie); ok {
				metadata.Title = title
				metadata.Artist = artist
				return metadata
			}
		}
	}

	// Try to parse "Title - Author" or "Author - Title" patterns
	if strings.Contains(filename, " - ") {
		// ParseDashFilename, not a bare (title, author) parse: when no author is
		// found the parser also says whether the left side may be a SERIES.
		// Splitting every authorless pair into series=left, title=right filed
		// refused real credits as series ("An Na - A Step from Heaven" ->
		// series "An Na"), and this runs for tagged files too whenever the
		// narrator is empty, so the bad series reached resolveSeriesID.
		p := authorname.ParseDashFilename(filename, filePath)
		switch {
		case p.Author != "":
			metadata.Title = p.Title
			metadata.Artist = p.Author
		case p.Parsed:
			if p.Series != "" {
				// The chapter-position check still applies: "Eldest - 02".
				metadata.Series = SeriesFromTitlePrefix([]string{p.Series, p.Title})
			}
			metadata.Title = p.Title
		default:
			// Not a two-part name: the last segment is the title, and the
			// first is the series unless either end is only a chapter position
			// -- "Eldest - 02" gave Series "Eldest" on one book per chapter,
			// and "02 - Eldest" gave Series "02". See SeriesFromTitlePrefix.
			parts := strings.Split(filename, " - ")
			if len(parts) >= 2 {
				metadata.Series = SeriesFromTitlePrefix(parts)
				metadata.Title = parts[len(parts)-1]
			} else {
				metadata.Title = filename
			}
		}
	} else {
		metadata.Title = filename
	}

	return metadata
}

// ExtractCoverArtBytes extracts embedded cover art from an audio file and returns
// the raw image bytes and MIME type. Returns nil data if no cover art is found.
//
// TagLib is asked when dhowden/tag cannot read the file, or finds no picture in
// an MP4, where it has missed some that TagLib finds.
func ExtractCoverArtBytes(filePath string) (data []byte, mimeType string, err error) {
	f, err := os.Open(filePath)
	if err != nil {
		return nil, "", fmt.Errorf("error opening file: %w", err)
	}
	defer f.Close()

	m, tagErr := tag.ReadFrom(f)
	if tagErr == nil {
		if pic := m.Picture(); pic != nil && len(pic.Data) > 0 {
			mime := pic.MIMEType
			if mime == "" {
				mime = "image/jpeg"
			}
			return pic.Data, mime, nil
		}
		if m.Format() != tag.MP4 {
			return nil, "", nil
		}
	}
	if !startsBlank(f) {
		// A TagLib failure adds nothing: the first reader's answer stands.
		if img, tlErr := taglib.ReadImage(filePath); tlErr == nil && len(img) > 0 {
			return img, http.DetectContentType(img), nil
		}
	}
	if tagErr != nil {
		return nil, "", fmt.Errorf("error reading tags: %w", tagErr)
	}
	return nil, "", nil
}
