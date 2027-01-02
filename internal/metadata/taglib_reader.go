// file: internal/metadata/taglib_reader.go
// guid: 9e8d7c6b-5a4f-3e2d-1c0b-9a8b7c6d5e4f

package metadata

import (
	"path/filepath"
	"strconv"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// BuildMetadataFromTaglibMap takes the flat key → values map returned by
// TagLib (both the CGO and WASM paths produce the same shape) and folds
// it into a Metadata struct using the same field-priority rules as the
// dhowden-based BuildMetadataFromTag. This exists so the taglib fallback
// path in ExtractMetadata can produce a result compatible with everything
// downstream — scanner, dedup, organize — without anyone needing to know
// which parser ultimately read the file.
//
// The key matching is intentionally forgiving: TagLib emits uppercase keys
// by default but individual formats can deliver lowercase or mixed-case
// variants (Vorbis comments especially), so we normalize to uppercase on
// lookup.
func BuildMetadataFromTaglibMap(tags map[string][]string, filePath string, metaLog logger.Logger) Metadata {
	if metaLog == nil {
		metaLog = logger.New("metadata")
	}
	// Normalize all keys to uppercase so lookups are case-insensitive.
	norm := make(map[string][]string, len(tags))
	for k, v := range tags {
		norm[strings.ToUpper(k)] = v
	}
	get := func(keys ...string) string {
		for _, k := range keys {
			if vs, ok := norm[strings.ToUpper(k)]; ok {
				for _, v := range vs {
					if cleaned := cleanTagValue(v); cleaned != "" {
						return cleaned
					}
				}
			}
		}
		return ""
	}

	var metadata Metadata

	metadata.Album = get("ALBUM")
	metadata.Title = get("TITLE")
	if metadata.Title == "" && metadata.Album != "" {
		metadata.Title = metadata.Album
	}
	if metadata.Title == "" {
		metadata.Title = strings.TrimSuffix(filepath.Base(filePath), filepath.Ext(filePath))
	}

	// Author priority: ALBUMARTIST > ARTIST > COMPOSER (composer is
	// narrator in audiobooks, so it's a last-ditch fallback).
	// ALBUMARTIST is the author (owner decision 2026-09-14). There is no guard for an ALBUMARTIST that holds the
	// narrator. The only code that ever wrote the narrator there was da064ef4c,
	// and its fix c81b39801 landed in the same push (adjacent on main, same
	// committer time, every release tag contains both), so no deployed build
	// wrote that state. A guard cannot tell it apart from an author narrating
	// their own book (ALBUMARTIST = NARRATOR = author, ARTIST = co-author), and
	// dropped the real author in that case.
	albumArtist := get("ALBUMARTIST", "ALBUM_ARTIST", "ALBUM ARTIST")
	artist := get("ARTIST")
	composer := get("COMPOSER")
	// Narrator precedence, shared with BuildMetadataFromTag: the explicit
	// NARRATOR tag first, then PERFORMER, then READER (keys are matched
	// case-insensitively).
	narratorTag := get("NARRATOR", "TXXX:NARRATOR", "©NRT", "PERFORMER", "TXXX:PERFORMER", "READER", "TXXX:READER")
	if narratorTag == "" {
		narratorTag = taggedReader(get("NARRATEDBY", "TXXX:NARRATEDBY", "NARRATED BY", "NARRATED_BY"))
	}
	creditNarrator := personCredits(&albumArtist, &artist, &composer)
	switch {
	case albumArtist != "":
		metadata.Artist = albumArtist
		metadata.AuthorSource = "taglib.albumartist"
	case artist != "":
		metadata.Artist = artist
		metadata.AuthorSource = "taglib.artist"
	case composer != "":
		metadata.Artist = composer
		metadata.AuthorSource = "taglib.composer"
	}

	metadata.Genre = get("GENRE")

	metadata.Narrator = narratorTag // the credits below fill a gap
	if metadata.Narrator == "" {
		metadata.Narrator = creditNarrator
	}

	metadata.Language = get("LANGUAGE")
	metadata.Publisher = get("PUBLISHER", "LABEL")
	metadata.Comments = get("DESCRIPTION", "COMMENT")

	// Year. TagLib gives a DATE property; the dhowden path understands
	// "YYYY", "YYYY-MM-DD", and year-in-noise formats, so mirror that.
	if dateStr := get("DATE", "YEAR", "ORIGINALDATE"); dateStr != "" {
		if y, err := strconv.Atoi(extractYearDigits(dateStr)); err == nil {
			metadata.Year = y
		}
	}

	// Track / disc position (for chapter ordering + album grouping).
	metadata.TrackNumber, metadata.TrackTotal = parseSlashPair(get("TRACKNUMBER", "TRACK", "TRCK"))
	metadata.DiscNumber, metadata.DiscTotal = parseSlashPair(get("DISCNUMBER", "DISC", "TPOS"))
	// Grouping (box-set/anthology divider).
	metadata.Grouping = get("GROUPING", "GRP1", "TIT1", "CONTENTGROUP")

	// Lossless capture of every tag (sans binary/artwork keys).
	allTags := make(map[string]string, len(norm))
	for k, vs := range norm {
		if binaryTagKeyRe.MatchString(k) {
			continue
		}
		for _, v := range vs {
			if cleaned := cleanTagValue(v); cleaned != "" {
				allTags[k] = cleaned
				break
			}
		}
	}
	if len(allTags) > 0 {
		metadata.AllTags = allTags
	}

	// Series and series index. Custom audiobook tags come first, then
	// the movement tags iTunes uses, then fall back to splitting the
	// album name on " - ".
	metadata.Series = get("SERIES", "SERIESNAME", "SERIES_NAME", "TXXX:SERIES", "MOVEMENTNAME", "MOVEMENT")
	seriesTag := metadata.Series
	if idxStr := get("SERIES_INDEX", "SERIESINDEX", "TXXX:SERIES_INDEX", "MOVEMENTNUMBER", "MOVEMENT_NUMBER"); idxStr != "" {
		if idx, err := strconv.Atoi(strings.TrimSpace(idxStr)); err == nil && idx > 0 {
			metadata.SeriesIndex, metadata.SeriesIndexTagged = idx, true
		}
	}
	if metadata.SeriesIndex == 0 && get("SERIES", "TXXX:SERIES") != "" && !metadata.namesASetOfBooks() {
		if idx, ok := partNumber(get("PART", "TXXX:PART", "SERIES-PART", "TXXX:SERIES-PART")); ok {
			metadata.SeriesIndex, metadata.SeriesIndexTagged = idx, true
		}
	}
	albumSeries, albumPosition, albumNumbered := numberedAlbum(metadata.Album)
	if metadata.Series == "" && albumNumbered {
		metadata.Series = albumSeries
	} else if metadata.Series == "" && strings.Contains(metadata.Album, " - ") {
		parts := strings.Split(metadata.Album, " - ")
		if len(parts) > 1 {
			metadata.Series = strings.TrimSpace(parts[0])
		}
	}
	if metadata.Series == "" && metadata.Comments != "" {
		if extracted := extractSeriesFromComments(metadata.Comments); extracted != "" {
			metadata.Series = extracted
		}
	}
	if metadata.Series == "" && !albumNumbered {
		if series, idx := extractSeriesFromVolumeString(metadata.Album); series != "" {
			metadata.Series = series
			if metadata.SeriesIndex == 0 && idx > 0 {
				metadata.SeriesIndex = idx
			}
		}
	}
	if _, _, titleNumbered := numberedAlbum(metadata.Title); metadata.Series == "" && !titleNumbered {
		if series, idx := extractSeriesFromVolumeString(metadata.Title); series != "" {
			metadata.Series = series
			if metadata.SeriesIndex == 0 && idx > 0 {
				metadata.SeriesIndex = idx
			}
		}
	}
	if metadata.Series != seriesTag {
		name, position := guessedSeriesName(metadata.Series)
		if metadata.Series = name; metadata.SeriesIndex == 0 {
			metadata.SeriesIndex = position
		}
	}
	if metadata.Series != seriesTag && NamesNoSeries(metadata.Series) {
		metadata.Series = ""
	}
	if metadata.SeriesIndex == 0 {
		metadata.SeriesIndex = albumPosition
	}
	if metadata.SeriesIndex == 0 {
		metadata.SeriesIndex = DetectVolumeNumber(metadata.Title)
	}

	if metadata.Narrator == "" {
		metadata.Narrator, metadata.NarratorFromComposer = metadata.creditedNarrator(artist, composer)
	}
	if metadata.Narrator == "" || metadata.NarratorFromComposer {
		if n := narratorInNames(filePath); n != "" {
			metadata.Narrator, metadata.NarratorFromComposer = n, false
		}
	}

	metadata.dropSetNumber()

	// External IDs.
	metadata.ISBN10 = normalizeISBN(get("ISBN10", "TXXX:ISBN10"))
	metadata.ISBN13 = normalizeISBN(get("ISBN13", "TXXX:ISBN13", "ISBN"))
	metadata.ASIN = get(TagASIN, "TXXX:"+TagASIN)
	metadata.FileTagASIN, _ = CanonicalASIN(get("ASIN", "TXXX:ASIN", "AUDIBLE_ASIN", "TXXX:AUDIBLE_ASIN"))
	metadata.OpenLibraryID = get("OPEN_LIBRARY_ID", "OPENLIBRARYID", "TXXX:OPEN_LIBRARY_ID")
	metadata.HardcoverID = get("HARDCOVER_ID", "HARDCOVERID", "TXXX:HARDCOVER_ID")
	metadata.GoogleBooksID = get("GOOGLE_BOOKS_ID", "GOOGLEBOOKSID", "TXXX:GOOGLE_BOOKS_ID")

	// Custom AUDIOBOOK_ORGANIZER_* round-trip tags.
	metadata.BookOrganizerID = get("AUDIOBOOK_ORGANIZER_BOOK_ID", "TXXX:AUDIOBOOK_ORGANIZER_BOOK_ID")
	metadata.OrganizerTagVersion = get("AUDIOBOOK_ORGANIZER_TAG_VERSION", "TXXX:AUDIOBOOK_ORGANIZER_TAG_VERSION")
	metadata.Edition = get("EDITION", "TXXX:EDITION")
	metadata.PrintYear = get("PRINT_YEAR", "PRINTYEAR", "TXXX:PRINT_YEAR")

	metaLog.Debug("taglib fallback read %d tag keys from %s", len(norm), filePath)
	return metadata
}

// normalizeISBN strips hyphens and whitespace from an ISBN-like string.
// Returns "" if the result isn't 10 or 13 digits (optionally with trailing X).
func normalizeISBN(s string) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range s {
		if (r >= '0' && r <= '9') || r == 'X' || r == 'x' {
			b.WriteRune(r)
		}
	}
	out := b.String()
	if len(out) != 10 && len(out) != 13 {
		return ""
	}
	return out
}
