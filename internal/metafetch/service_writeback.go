// file: internal/metafetch/service_writeback.go
// guid: fad73c11-30c2-4fdc-addd-45afef25d792

package metafetch

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/langnorm"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/fileops"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/organizer"
	"github.com/falkcorp/audiobook-organizer/internal/tagger"
	"github.com/falkcorp/audiobook-organizer/internal/util"
)

// writeBackLog carries the write-back's protected-skip and summary lines.
var writeBackLog = logger.New("metafetch-writeback")

// logProtectedWriteSkip records a per-file write the protected-path guard
// refused. It is a skip, counted apart from failures.
func logProtectedWriteSkip(path string, err error) {
	writeBackLog.Info("write-back: skipping protected file %s: %v", logger.SanitizeLogValue(path), err)
}

// sortedKeys returns a tag map's keys in a stable order so a failure log names
// which tags were being written. Without it a write-back failure told you only
// that "a write failed" — not whether it was trying to set one field or twenty,
// which is the difference between a benign retry and a book about to be
// rewritten wholesale.
func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// metadataSourceTag turns a human-readable source name from
// metadata.MetadataSource.Name() into a tag-safe slug under the
// metadata:source:* namespace. Returns "" for empty inputs so
// the caller can skip the tag write.
//
//	"Hardcover"          → "metadata:source:hardcover"
//	"Open Library"       → "metadata:source:open_library"
//	"Google Books"       → "metadata:source:google_books"
//	"Audnexus (Audible)" → "metadata:source:audnexus"
//	"Audible"            → "metadata:source:audible"
func MetadataSourceTag(name string) string {
	// The slug rules live in MetadataSourceSlug (source_rank.go) so the tag
	// this writes and the rank table the metadata upgrade reads it back with
	// can never disagree on a spelling.
	slug := MetadataSourceSlug(name)
	if slug == "" {
		return ""
	}
	return "metadata:source:" + slug
}

// MetadataLanguageTag turns a language string from a metadata source into a
// tag under the metadata:language:* namespace: the ISO 639-1 code of a known
// language (langnorm.Code: "en", "eng", "English" -> "en"), otherwise the
// lower-cased value with spaces as underscores, so an unknown language is
// still filterable. "" for an empty value or a placeholder ("und", "XXX").
func MetadataLanguageTag(lang string) string {
	code := langnorm.Code(lang)
	if code == "" {
		return ""
	}
	return "metadata:language:" + strings.ReplaceAll(code, " ", "_")
}

// buildTagMap constructs the tag map shared by all write-back paths.
// Includes all available metadata fields — standard and custom tags.
func (mfs *Service) BuildTagMap(
	albumTitle, trackTitle, artist, narrator string, year int, track string,
) map[string]any {
	tagMap := make(map[string]any)
	tagMap["title"] = trackTitle
	tagMap["album"] = albumTitle
	if artist != "" {
		tagMap["artist"] = artist
	}
	if narrator != "" {
		tagMap["narrator"] = narrator
	}
	if year > 0 {
		tagMap["year"] = year
	}
	tagMap["genre"] = defaultGenreTag
	if track != "" {
		tagMap["track"] = track
	}
	return tagMap
}

// defaultGenreTag is the genre written into a file that has none, for a book
// with no genre stored. It never replaces a genre the file has
// (filterTagsAgainst).
const defaultGenreTag = "Audiobook"

// setGenreTag puts the genres stored on book into tagMap in place of
// defaultGenreTag.
func setGenreTag(tagMap map[string]any, book *database.Book) {
	if book.Genre == nil {
		return
	}
	if genre := strings.TrimSpace(*book.Genre); genre != "" {
		tagMap["genre"] = genre
	}
}

// leadingTrackRe matches the track number, or several, in front of a title:
// "01 - " or "1 - 1 - ". Four digits are a year or a real title ("1984 - ...").
var leadingTrackRe = regexp.MustCompile(`^(?:\d{1,3} - )+`)

// withoutTrackPrefix is title without the track numbers in front of it. A book
// title can carry one of its own ("1 - Agent G: Saboteur", taken from its first
// file); numbering that as it is gave "1 - 1 - Agent G: Saboteur". A title that
// is nothing but numbers is kept.
func withoutTrackPrefix(title string) string {
	title = strings.TrimSpace(title)
	if bare := strings.TrimSpace(leadingTrackRe.ReplaceAllString(title, "")); bare != "" {
		return bare
	}
	return title
}

// generatedChapterTitle is the synthetic title of one file of a multi-file
// book: a track number zero-padded to the width of totalTracks, " - ", then the
// book title (e.g. "01 - The Long Way Home").
func generatedChapterTitle(trackNum, totalTracks int, bookTitle string) string {
	return fmt.Sprintf("%0*d - %s", len(strconv.Itoa(totalTracks)), trackNum, withoutTrackPrefix(bookTitle))
}

// chapterTitleFor decides what to write into the "title" tag of one file of a
// multi-file book. It returns the title to write, or "" meaning "leave the
// file's existing title alone".
//
// The synthetic "NN - Book Title" form is only a fallback. Real per-chapter
// titles ("Chapter 1: The Long Way Home", "Prologue", "Epilogue") are genuine
// metadata worth keeping, and the write-back paths used to overwrite them
// unconditionally on every run — so a library's chapter titles were flattened to
// "01 - Book Title", "02 - Book Title", ... and the original text was gone.
//
// A title is treated as ours-to-replace when it is empty, or when it is the book
// title with or without track numbers in front: a bulk tag-set that left every
// file identical, which carries no per-chapter information, or our own output
// from a previous run, so renumbering still works. Any other title is a human or
// publisher chapter title, which we keep.
func chapterTitleFor(currentTitle, generated, bookTitle string) string {
	cur := strings.TrimSpace(currentTitle)
	if cur == "" || withoutTrackPrefix(cur) == withoutTrackPrefix(bookTitle) {
		return generated
	}
	return ""
}

// replaceableSegmentTitles reports, per file of a multi-file book, whether its
// stored title says nothing about that file and may give way to a generated one.
// Players show these titles as the book's chapter names, and the change history
// does not hold them, so a real one ("Prologue", "Ch01 Wool") must survive an
// apply. A title is replaceable when it is
//   - empty, or the book title with or without track numbers in front
//     (chapterTitleFor, the rule for the tag in the file);
//   - one this pass generated, whatever the book was called then: it ends in the
//     row's own stored "track_count" ("track/count" until 2026-08-15);
//   - the same on every file once track numbers are taken off, such as the
//     book's old title.
func replaceableSegmentTitles(files []database.BookFile, bookTitle string) []bool {
	out := make([]bool, len(files))
	same := len(files) > 1
	for i, f := range files {
		cur := strings.TrimSpace(f.Title)
		generated := false
		for _, sep := range []string{"_", "/"} {
			generated = generated || strings.HasSuffix(cur, fmt.Sprintf(" - %d%s%d", f.TrackNumber, sep, f.TrackCount))
		}
		out[i] = cur == "" || generated || withoutTrackPrefix(cur) == withoutTrackPrefix(bookTitle)
		same = same && withoutTrackPrefix(cur) == withoutTrackPrefix(files[0].Title)
	}
	if same {
		for i := range out {
			out[i] = true
		}
	}
	return out
}

// buildFullTagMap constructs a tag map with ALL available metadata from the book record,
// including custom tags for fields that don't have standard audio tag equivalents.
func (mfs *Service) BuildFullTagMap(
	book *database.Book, albumTitle, trackTitle, artist, narrator string, year int, track string,
) map[string]any {
	tagMap := mfs.BuildTagMap(albumTitle, trackTitle, artist, narrator, year, track)
	setGenreTag(tagMap, book)

	// Add fields that have standard or custom tag equivalents
	if book.Language != nil && *book.Language != "" {
		tagMap["language"] = *book.Language
	}
	if book.Publisher != nil && *book.Publisher != "" {
		tagMap["publisher"] = *book.Publisher
	}
	if book.Description != nil && *book.Description != "" {
		tagMap["description"] = *book.Description
	}
	if book.ISBN10 != nil && *book.ISBN10 != "" {
		tagMap["isbn10"] = *book.ISBN10
	}
	if book.ISBN13 != nil && *book.ISBN13 != "" {
		tagMap["isbn13"] = *book.ISBN13
	}
	if book.ASIN != nil && *book.ASIN != "" {
		tagMap["asin"] = *book.ASIN
	}

	// Series info as custom tags
	if book.SeriesID != nil {
		if series, err := mfs.db.GetSeriesByID(*book.SeriesID); err == nil && series != nil {
			tagMap["series"] = series.Name
		}
	}
	if book.SeriesSequence != nil {
		tagMap["series_index"] = *book.SeriesSequence
	}

	// External provider IDs (written as AUDIOBOOK_ORGANIZER_* custom tags)
	tagMap["book_id"] = book.ID
	if book.OpenLibraryID != nil && *book.OpenLibraryID != "" {
		tagMap["open_library_id"] = *book.OpenLibraryID
	}
	if book.HardcoverID != nil && *book.HardcoverID != "" {
		tagMap["hardcover_id"] = *book.HardcoverID
	}
	if book.GoogleBooksID != nil && *book.GoogleBooksID != "" {
		tagMap["google_books_id"] = *book.GoogleBooksID
	}

	// Edition and print year
	if book.Edition != nil && *book.Edition != "" {
		tagMap["edition"] = *book.Edition
	}
	if book.PrintYear != nil && *book.PrintYear > 0 {
		tagMap["print_year"] = fmt.Sprintf("%d", *book.PrintYear)
	}

	return tagMap
}

// filterUnchangedTags reads the current tags from filePath and removes any
// entries from tagMap whose values already match, so only changed fields are
// written back to the file.
//
// WHY: Custom AUDIOBOOK_ORGANIZER_* tags must be compared via the
// metadata.Metadata struct fields (BookOrganizerID, Edition, PrintYear, etc.)
// so that unchanged custom tags don't force a full write-back and inflate
// copy-on-write (.bak-*) churn. Each tag name in the tagMap (e.g. "book_id")
// maps 1:1 to a Metadata field and is enumerated below per metadata/custom_tags.go.
func FilterUnchangedTags(filePath string, tagMap map[string]any) map[string]any {
	current, err := metadata.ExtractMetadata(filePath, nil)
	if err != nil {
		// Can't read current tags — write everything to be safe
		return tagMap
	}
	return withGuessedTags(filePath, tagMap, filterTagsAgainst(filePath, current, tagMap))
}

// guessableTags maps each tag map key whose value metadata.ExtractMetadata can
// make up to the properties the writer sets for it. A file without the tag
// still reads as having a value: the series and its number come from the album,
// title or description, the title from the album or file name, the author from
// the composer, the narrator from the artist.
var guessableTags = map[string][]string{
	"title":        {"TITLE"},
	"artist":       {"ARTIST", "ALBUMARTIST"},
	"narrator":     {"NARRATOR", "PERFORMER"},
	"series":       {"SERIES"},
	"series_index": {"SERIES_INDEX"},
}

// withGuessedTags puts back into filtered, what filterTagsAgainst left of
// tagMap, the keys it dropped although the file holds none of their tags. Such
// a value only matched a guess, and the same write can replace the tag it was
// guessed from: a series read from the old album was left out of the file and
// then gone with that album (3 of 10 books, 2026-12-27).
func withGuessedTags(path string, tagMap, filtered map[string]any) map[string]any {
	var dropped []string
	for key := range guessableTags {
		if v, wanted := tagMap[key]; !wanted || v == "" {
			continue // the writer has no empty tag to write
		}
		if _, kept := filtered[key]; !kept {
			dropped = append(dropped, key)
		}
	}
	if len(dropped) == 0 {
		return filtered
	}
	raw, err := metadata.ReadRawTags(path)
	if err != nil {
		// TagLib cannot open the file, so whether the tags are there stays
		// unknown. Writing them anyway would do so again on every run.
		writeBackLog.Warn("write-back: cannot check which tags %s really holds: %s",
			logger.SanitizeLogValue(path), logger.SanitizeLogValue(err.Error()))
		return filtered
	}
	for _, key := range dropped {
		if !holdsAny(raw, guessableTags[key]) {
			filtered[key] = tagMap[key]
		}
	}
	return filtered
}

// lacksTitleTag reports whether the file is known to hold no title tag. A file
// TagLib cannot open counts as having one, so its title is left alone.
func lacksTitleTag(path string) bool {
	raw, err := metadata.ReadRawTags(path)
	if err != nil {
		writeBackLog.Warn("write-back: cannot check whether %s holds a title: %s",
			logger.SanitizeLogValue(path), logger.SanitizeLogValue(err.Error()))
		return false
	}
	return !holdsAny(raw, guessableTags["title"])
}

// holdsAny reports whether raw has a value for one of props.
func holdsAny(raw map[string][]string, props []string) bool {
	for _, prop := range props {
		for _, v := range raw[prop] {
			if strings.TrimSpace(v) != "" {
				return true
			}
		}
	}
	return false
}

// currentTagValueMap renders a file's current tags under the keys the tag
// writer takes, the comparison half of filterTagsAgainst.
func currentTagValueMap(current metadata.Metadata) map[string]string {
	trackCur := ""
	if current.TrackNumber > 0 {
		if current.TrackTotal > 0 {
			trackCur = fmt.Sprintf("%d/%d", current.TrackNumber, current.TrackTotal)
		} else {
			trackCur = fmt.Sprintf("%d", current.TrackNumber)
		}
	}

	currentVals := map[string]string{
		"title":       current.Title,
		"album":       current.Album,
		"artist":      current.Artist,
		"composer":    current.Narrator,
		"narrator":    current.Narrator,
		"genre":       current.Genre,
		"year":        fmt.Sprintf("%d", current.Year),
		"language":    current.Language,
		"series":      current.Series,
		"asin":        current.ASIN,
		"description": current.Comments, // description is stored in comments field
		// Custom AUDIOBOOK_ORGANIZER_* tag mappings from metadata/custom_tags.go:
		// These map input keys (e.g. "book_id") to Metadata struct fields.
		"book_id":         current.BookOrganizerID,
		"open_library_id": current.OpenLibraryID,
		"hardcover_id":    current.HardcoverID,
		"google_books_id": current.GoogleBooksID,
		"edition":         current.Edition,
		"print_year":      current.PrintYear,
	}
	if trackCur != "" {
		currentVals["track"] = trackCur
	}
	if current.Publisher != "" {
		currentVals["publisher"] = current.Publisher
	}
	if current.SeriesIndex > 0 {
		currentVals["series_index"] = fmt.Sprintf("%d", int(current.SeriesIndex))
	}
	if current.ISBN10 != "" {
		currentVals["isbn10"] = current.ISBN10
	}
	if current.ISBN13 != "" {
		currentVals["isbn13"] = current.ISBN13
	}

	return currentVals
}

// filterTagsAgainst is the pure comparison half of FilterUnchangedTags, split
// out so the mapping can be unit-tested against a constructed Metadata without
// synthesizing a real audio file on disk.
//
// This split exists because every pre-existing FilterUnchangedTags test pointed
// at a nonexistent path: ExtractMetadata failed, the function returned tagMap
// untouched, and the comparison below never ran. Those tests passed no matter
// what the mapping did — one of them even asserted that "track" survives,
// pinning the bug in place as if it were intended behavior.
func filterTagsAgainst(filePath string, current metadata.Metadata, tagMap map[string]any) map[string]any {
	// Build a map of known tag names to their current values. Every custom tag
	// key emitted by the writer (via metadata/taglib_tagmap.go buildWriteTagMap)
	// must have an entry here, mapping the input key to the corresponding
	// Metadata field value.
	// "track" is emitted unconditionally by the multi-file write path
	// (BuildTagMap adds it whenever track != "", and the multi-file branch always
	// passes "n/total"). Until this entry existed it fell through to the
	// unknown-key branch below and was ALWAYS written, which made
	// len(tagMap) == 0 unreachable for every multi-file book — so each one
	// rewrote every one of its files on every single write-back run, forever.
	//
	// Render the on-disk value in the same "n/total" shape the writer produces.
	// A file tagged with a bare "3" (TrackTotal == 0) renders as "3", won't match
	// "3/12", and is written once — after which it carries the pair and matches.
	// TrackNumber == 0 means we could not read a track at all: leave the key out
	// so the unknown-key branch writes it, which is the correct conservative call.
	currentVals := currentTagValueMap(current)

	filtered := make(map[string]any, len(tagMap))
	for k, v := range tagMap {
		cur, ok := currentVals[k]
		if !ok {
			// Unknown field — always write.
			// Log unknown keys so new custom tags are added consciously to
			// the mapping above rather than silently forcing writes.
			// ("track" used to be the example here; it is mapped above now.
			// This warn is only a real signal once every emitted key is mapped,
			// so do not add new writer keys without a currentVals entry.)
			// Name the FILE, not just the key. This warn used to carry only the
			// key, so it told you a tag was being force-written every run and
			// gave you no way to find which file or book it was on.
			slog.Warn("write-back: unmapped tag key, forcing a write",
				"key", k,
				"value", v,
				"path", filePath,
				"title", current.Title,
				"album", current.Album,
				"hint", "add this key to currentVals in filterTagsAgainst or it rewrites the file on every run")
			filtered[k] = v
			continue
		}
		if k == "genre" && v == defaultGenreTag && cur != "" {
			continue // the stand-in never replaces the file's own genre
		}
		newStr := fmt.Sprintf("%v", v)
		if newStr != cur {
			filtered[k] = v
		}
	}

	if len(filtered) == 0 {
		return filtered
	}
	return filtered
}

// generateSegmentTitles numbers a book's files and gives a title to each one
// whose own says nothing about it (replaceableSegmentTitles). The file of a
// one-file book takes the book title.
func (mfs *Service) generateSegmentTitles(bookID string, bookTitle string) error {
	bookFiles, err := mfs.db.GetBookFiles(bookID)
	if err != nil {
		return fmt.Errorf("list book files: %w", err)
	}
	bookFiles = dedupeBookFilesByPath(bookID, bookFiles)
	if len(bookFiles) == 0 {
		return nil
	}

	// Sort by track number (0 last), then filepath
	byPath := database.FileNamesDecidePlayOrder(bookFiles)
	sort.Slice(bookFiles, func(i, j int) bool {
		if byPath {
			return util.NaturalLess(bookFiles[i].FilePath, bookFiles[j].FilePath)
		}
		ti := bookFiles[i].TrackNumber
		tj := bookFiles[j].TrackNumber
		if ti != 0 && tj != 0 {
			if ti != tj {
				return ti < tj
			}
		} else if ti != 0 {
			return true
		} else if tj != 0 {
			return false
		}
		return util.NaturalLess(bookFiles[i].FilePath, bookFiles[j].FilePath)
	})

	totalTracks := len(bookFiles)
	stored := make([]metadata.TagPlacement, len(bookFiles))
	highest := 0
	for i, f := range bookFiles {
		stored[i] = metadata.TagPlacement{Track: f.TrackNumber, Disc: f.DiscNumber}
		highest = max(highest, f.TrackNumber)
	}
	if missing, _ := missingParts(stored); missing {
		totalTracks = max(totalTracks, highest)
	}

	// The per-file DISPLAY title, not a path. This is the one thing the old
	// segment_title_format config key still fed, so the key is gone but the
	// format survives as a constant — a book_file.Title is a database field and
	// has nothing to do with where the file lives on disk.
	//
	// Each row is written with a field-level patch (track, track count, maybe title)
	// rather than a whole-row UpdateBookFile of the copy read above, which would
	// revert any column another writer committed since (enrich-book-files'
	// Duration, a hash backfill). IfTrackNumber pins the track the title was
	// computed from: a row renumbered since the read is left alone.
	replaceable := replaceableSegmentTitles(bookFiles, bookTitle)
	for i := range bookFiles {
		fileID := bookFiles[i].ID
		readTrack := bookFiles[i].TrackNumber
		// Auto-assign track numbers if zero
		track := readTrack
		if track == 0 {
			track = i + 1
		}
		patch := database.BookFileFieldPatch{
			TrackNumber:   &track,
			TrackCount:    &totalTracks,
			IfTrackNumber: &readTrack,
		}
		if replaceable[i] || len(bookFiles) == 1 {
			title := organizer.FormatSegmentTitle(organizer.DefaultSegmentTitleFormat, bookTitle, track, totalTracks)
			patch.Title = &title
		}
		_, _, err := mfs.db.PatchBookFileFields(bookID, fileID, patch)
		switch {
		case errors.Is(err, database.ErrBookFileChangedSince):
			segmentTitleLog.Info("segment title for file %s skipped: %v", fileID, err)
		case err != nil:
			segmentTitleLog.Warn("failed to update book file title for %s: %v", fileID, err)
		}
	}

	return nil
}

// trackNumberLog reports books whose numbers show missing parts.
var trackNumberLog = logger.New("metafetch.track-numbers")

// segmentTitleLog is generateSegmentTitles' logger.
var segmentTitleLog = logger.New("metafetch.segment-titles")

// renameSyncLog is the rename pipelines' DB-sync logger.
var renameSyncLog = logger.New("metafetch.rename")

// persistRenamedBookPath records a book's post-rename FilePath. It writes
// ONLY FilePath, onto a fresh copy inside ModifyBook: the rename pipelines
// used to UpdateBook the whole row they read before the (slow) disk rename,
// which reverted any apply or edit that landed during it. book.FilePath is
// updated too, for the caller's later steps.
//
// The files have already moved when this runs, so the write is retried and,
// if it still fails, the {oldPath, newPath} pair is recorded for
// maintenance.repoint-unrecorded-renames (writeMovedPath). The error is still
// returned. Re-running the ModifyBook closure is idempotent: a row already at
// newPath is a skipped write, not a failure.
func (mfs *Service) persistRenamedBookPath(ctx context.Context, id string, book *database.Book, oldPath, newPath string) error {
	rec := organizer.RenamePathWriteFailure{BookID: id, OldPath: oldPath, NewPath: newPath}
	err := mfs.writeMovedPath(ctx, rec, func() error {
		res, err := mfs.db.ModifyBook(id, func(fresh *database.Book) error {
			if fresh.FilePath == newPath {
				return database.ErrSkipBookWrite
			}
			fresh.FilePath = newPath
			return nil
		})
		if err != nil {
			return err
		}
		if res == nil {
			return fmt.Errorf("book %s no longer exists", id)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("record renamed path %s for book %s: %w", newPath, id, err)
	}
	book.FilePath = newPath
	return nil
}

// persistBookPathAfterRename points the book at the files a rename just moved:
// the file itself for a one-file book, the folder for a multi-file book that
// has it to itself (organizer.BookPathForFiles). files are the book's rows,
// already carrying their new paths.
//
// Until 2026-12-22 both rename pipelines used the first moved file's folder
// whatever the book held, so renaming a one-file book in a shared folder made
// it claim every other book in there.
func (mfs *Service) persistBookPathAfterRename(ctx context.Context, id string, book *database.Book, moved []FileRenameEntry, files []database.BookFile) error {
	landed := make([]string, 0, len(moved))
	for _, e := range moved {
		landed = append(landed, e.TargetPath)
	}
	newPath := organizer.BookPathForFiles(mfs.db, id, landed, files)
	if newPath == book.FilePath {
		return nil
	}
	if err := mfs.persistRenamedBookPath(ctx, id, book, book.FilePath, newPath); err != nil {
		return err
	}
	renameSyncLog.Info("updated book path for %s to %s", logger.SanitizeLogValue(id), logger.SanitizeLogValue(newPath))
	return nil
}

// writeMovedBookFile writes a book_file row whose file has already moved to
// bf.FilePath, retrying and recording the pair on final failure.
func (mfs *Service) writeMovedBookFile(ctx context.Context, bookID string, bf *database.BookFile, oldPath string) error {
	rec := organizer.RenamePathWriteFailure{
		BookID: bookID, BookFileID: bf.ID, OldPath: oldPath, NewPath: bf.FilePath, NewITunesPath: bf.ITunesPath,
	}
	if err := mfs.writeMovedPath(ctx, rec, func() error { return mfs.db.UpdateBookFile(bf.ID, bf) }); err != nil {
		return fmt.Errorf("record moved file %s at %s: %w", bf.ID, bf.FilePath, err)
	}
	return nil
}

// runApplyPipeline runs the file rename pipeline after metadata is applied.
// rename is the entry's decision (rename_decision.go), handed in: the pipeline
// does not read auto_rename_on_apply itself.
// For protected books (iTunes/import paths), it tags the library copy instead of
// the original, and renames nothing: the source files must stay where they are,
// and the copy is another book (ErrRenameOtherBook).
func (mfs *Service) runApplyPipeline(ctx context.Context, id string, book *database.Book, targetID string, intent FetchIntent, writeTags, rename bool, pt *ApplyPhaseTimings) (tagWriteResult, error) {
	// If the book is in a protected path, run the pipeline on the library copy
	// instead: targetID, the one its job locked (lockLibraryCopy). A book that
	// now resolves to anything else is an error, not a switch to a copy the job
	// does not hold. fileWorkTarget is also what picks the lock key below, so
	// the lock and the files written cannot name different books.
	target, err := mfs.fileWorkTarget(book, targetID, intent)
	if err != nil {
		return tagWriteResult{}, fmt.Errorf("apply pipeline: %w", err)
	}
	if target == nil {
		slog.Warn("runApplyPipeline skipping protected book: no library copy exists",
			"book_id", logger.SanitizeLogValue(id), "book_title", logger.SanitizeLogValue(book.Title),
			"protected_path", logger.SanitizeLogValue(book.FilePath),
			"hint", "book lives under a protected path (iTunes/import); rename and tag-write are skipped until a library copy is made")
		return tagWriteResult{}, nil
	}
	ownFiles := target.ID == book.ID
	if !ownFiles {
		slog.Info("runApplyPipeline using library copy for protected book: its tags are written, its files are not renamed",
			"libCopyID", logger.SanitizeLogValue(target.ID), "bookID", logger.SanitizeLogValue(id))
		id = target.ID
		book = target
	}

	// The rename runs holding the lock on the files' CURRENT path. Before the
	// tag write the lock is swapped for one on the post-rename path (below),
	// the order internal/server/metadata_ops.go's bulk write-back uses. One
	// lock held across both would put the tag write under the pre-rename key.
	lockStart := time.Now()
	release := mfs.lockPath(book.FilePath)
	pt.Since(PhaseLockWait, lockStart)
	renameStart := time.Now()
	defer func() { release() }()

	bookFiles, err := mfs.db.GetBookFiles(id)
	if err != nil {
		return tagWriteResult{}, fmt.Errorf("list book files: %w", err)
	}
	bookFiles = dedupeBookFilesByPath(id, bookFiles)
	if len(bookFiles) == 0 {
		return tagWriteResult{}, nil
	}

	// Plan the rename through the Organizer — same store lookups for
	// author/series, same "Unknown Author" fallback, same naming patterns as the
	// organize path. The hand-rolled FormatVars + path_format block that used to
	// live here computed a DIFFERENT target, which is what made organize and
	// apply drag books back and forth between two answers.
	//
	// Only for the book's own files: a library copy is not renamed, so a plan
	// for it that fails must not stop its tags.
	var entries []FileRenameEntry
	if ownFiles {
		entries, err = newPathOrganizer(mfs.db).ComputeTargetPaths(book, bookFiles)
		if err != nil {
			// A broken naming pattern must not fall through to a rename.
			return tagWriteResult{}, fmt.Errorf("compute target paths for book %s: %w", id, err)
		}

		// A book's rows can still point into the iTunes tree even when its
		// book path is under the library. Never move such a file.
		entries = mfs.dropProtectedRenameEntries(id, entries)
	}

	if len(entries) > 0 && rename && !hasCheckpoint(mfs.db, id, phaseRename) &&
		!organizer.ApplyRenameBlocked(mfs.db, id, targetPathsOf(entries)) {
		renameResult, renameErr := RenameFiles(entries, applyCollisionPolicy(mfs.db, id))
		// Even when RenameFiles returns an error, entries in
		// renameResult.Succeeded have physically moved on disk — their DB
		// paths MUST still be updated below, or the library loses track of
		// files that did move. The error is returned after the DB sync,
		// before the rename checkpoint is set.
		if len(renameResult.Skipped) > 0 {
			// Name the files. This used to log only the count, which told you
			// something was wrong and nothing about what — you could not find the
			// offending file without going and diffing the library by hand.
			//
			// Capped so one pathological book cannot flood the log; the count is
			// always reported in full so a truncated list is never mistaken for
			// the whole set.
			const maxListed = 20
			skippedPaths := make([]string, 0, min(len(renameResult.Skipped), maxListed))
			for i, e := range renameResult.Skipped {
				if i >= maxListed {
					break
				}
				skippedPaths = append(skippedPaths, e.SourcePath)
			}
			slog.Warn("files skipped during rename (source missing on disk)",
				"book_id", logger.SanitizeLogValue(id),
				"book_title", book.Title,
				"skipped_count", len(renameResult.Skipped),
				"total_files", len(bookFiles),
				"listed", len(skippedPaths),
				"truncated", len(renameResult.Skipped) > maxListed,
				"missing_sources", skippedPaths)
		}

		// Update book file records with new paths (only for succeeded renames).
		// A DB write that fails here leaves a file that moved on disk recorded
		// at its old path, so every such failure is logged with the new path and
		// returned below, before the rename checkpoint. A later run does NOT
		// repair it: the row's old path no longer exists, so RenameFiles reports
		// it as a missing source and skips it.
		var dbSyncErrs []error
		bfMap := make(map[string]*database.BookFile, len(bookFiles))
		for i := range bookFiles {
			bfMap[bookFiles[i].ID] = &bookFiles[i]
		}
		for _, entry := range renameResult.Succeeded {
			if bf, ok := bfMap[entry.SegmentID]; ok {
				bf.FilePath = entry.TargetPath
				bf.ITunesPath = ComputeITunesPath(entry.TargetPath)
				if err := mfs.writeMovedBookFile(ctx, id, bf, entry.SourcePath); err != nil {
					dbSyncErrs = append(dbSyncErrs, err)
				}
			}
			// Record path change for each successful rename
			if entry.SourcePath != entry.TargetPath {
				_ = mfs.db.RecordPathChange(&database.BookPathChange{
					BookID:     id,
					OldPath:    entry.SourcePath,
					NewPath:    entry.TargetPath,
					ChangeType: "rename",
				})
				// Dual-write to unified activity log
				if mfs.activityService != nil {
					_ = mfs.activityService.Record(database.ActivityEntry{
						Tier:    "change",
						Type:    "rename",
						Level:   "info",
						Source:  "background",
						BookID:  id,
						Summary: fmt.Sprintf("Moved: %s → %s", filepath.Base(entry.SourcePath), filepath.Base(entry.TargetPath)),
						Details: map[string]any{"old_path": entry.SourcePath, "new_path": entry.TargetPath},
					})
				}
			}
		}

		// Update the book's file_path to follow its files.
		if len(renameResult.Succeeded) > 0 {
			if err := mfs.persistBookPathAfterRename(ctx, id, book, renameResult.Succeeded, bookFiles); err != nil {
				dbSyncErrs = append(dbSyncErrs, err)
			}
		}

		// A file that moved on disk but whose new path did not reach the
		// database is a failed rename: return it before the checkpoint.
		if len(dbSyncErrs) > 0 {
			if renameErr != nil {
				recordRenameCollisionFailure(mfs.db, id, renameResult, renameErr)
			}
			mfs.recordRenameOutcome(ctx, id, errors.Join(append(dbSyncErrs, renameErr)...))
			return tagWriteResult{}, fmt.Errorf("rename files: moved on disk but not recorded in the database: %w",
				errors.Join(append(dbSyncErrs, renameErr)...))
		}

		// DB paths for every succeeded rename are persisted; now surface the
		// rename failure.
		//
		// The checkpoint is still NOT set here, so a TRANSIENT failure (a NAS
		// blip, a stranded temp waiting to be resumed) is retried by the next
		// apply run exactly as before. What changed is that an UNRESOLVED
		// COLLISION also gets a durable record, which excludes this book from
		// later runs until the blocking file goes away, changes, or the book
		// starts targeting a different path — see organizer.ApplyRenameBlocked.
		// Without it the same book re-attempted the same doomed rename on every
		// run, forever, and never advanced past phaseRename.
		if renameErr != nil {
			recordRenameCollisionFailure(mfs.db, id, renameResult, renameErr)
			mfs.recordRenameOutcome(ctx, id, renameErr)
			return tagWriteResult{}, fmt.Errorf("rename files: %w", renameErr)
		}
		if len(renameResult.Succeeded) > 0 {
			mfs.recordRenameOutcome(ctx, id, nil)
		}
		organizer.ClearApplyRenameFailure(mfs.db, id)
		setCheckpoint(mfs.db, id, phaseRename)
	}

	// Always ensure itunes_path is set on each BookFile if a mapping exists.
	for i := range bookFiles {
		if bookFiles[i].ITunesPath == "" {
			if itunesPath := ComputeITunesPath(bookFiles[i].FilePath); itunesPath != "" {
				bookFiles[i].ITunesPath = itunesPath
				if err := mfs.db.UpdateBookFile(bookFiles[i].ID, &bookFiles[i]); err != nil {
					slog.Warn("failed to update itunes_path for book file", "id", bookFiles[i].ID, "error", err)
				}
			}
		}
	}

	// Swap the rename lock for one on the post-rename path: the rename may have
	// moved the files, and the tag write must serialize against whoever writes
	// them at their NEW location.
	pt.Since(PhaseRename, renameStart)
	release()
	if fresh, ferr := mfs.db.GetBookByID(id); ferr == nil && fresh != nil {
		book = fresh
	}
	lockStart = time.Now()
	release = mfs.lockPath(book.FilePath)
	pt.Since(PhaseLockWait, lockStart)

	// Write metadata tags to audio files.
	//
	// tags.handled is set whenever this pipeline OWNS the tag write for the
	// run -- it wrote them now, an interrupted earlier attempt already did
	// (checkpoint), or the write failed. FinishApplyFileWork reads it so a
	// caller that also asked for tags does not write them a second time; before
	// 2026-09-12 every apply caller followed this with its own
	// WriteBackMetadataForBook and each book's files were tagged twice.
	var tags tagWriteResult
	if writeTags && config.AppConfig.AutoWriteTagsOnApply {
		tags.handled = true
		if !hasCheckpoint(mfs.db, id, phaseTags) {
			// id is the target's own id here, and targetID names that book.
			if written, err := mfs.writeTags(ctx, id, targetID, intent, pt); err != nil {
				tags.err = err
				slog.Warn("tag writing failed for book",
					"book_id", logger.SanitizeLogValue(id), "book_title", logger.SanitizeLogValue(book.Title),
					"book_path", logger.SanitizeLogValue(book.FilePath), "error", logger.SanitizeLogValue(err.Error()))
			} else {
				slog.Info("wrote metadata tags to file(s) for book", "value", written, "id", logger.SanitizeLogValue(id))
				setCheckpoint(mfs.db, id, phaseTags)
			}
		}
	}

	postStart := time.Now()
	// All phases complete — clear checkpoints.
	clearCheckpoints(mfs.db, id)
	pt.Since(PhaseDBPost, postStart)
	return tags, nil
}

// WriteBackMetadataForBook reads current DB metadata for the book, resolves authors and
// narrators, writes comprehensive tags to all active audio file segments, and records a
// history entry. It is called by POST /api/v1/audiobooks/:id/write-back, the
// bulk write-back and the batch save.
//
// LOCKING. It takes the apply file work's locks, in the same order (see
// lockBook): the book's own lock; its library copy's, through lockLibraryCopy,
// which makes a protected book's copy under the version-group lock; then the
// path lock on the files it writes, resolved after both. Until 2026-09-12 it
// took none and made the copy with no lock, and its server callers held a
// path lock from the same table around it -- path-then-book once a book lock
// is inside, the reverse of every apply's order. A caller must not hold any
// key from that table (SetPathLocker) around it; none is reentrant. The
// internal tag write (writeTags) calls writeBackForBook directly, never this,
// because it already holds these locks.
func (mfs *Service) WriteBackMetadataForBook(id string, intent FetchIntent, segmentFilter ...[]string) (int, error) {
	return mfs.WriteBackMetadataForBookContext(context.Background(), id, intent, segmentFilter...)
}

// WriteBackMetadataForBookContext is WriteBackMetadataForBook under ctx. The
// ctx reaches every tag and cover write the write-back makes, so a ctx wrapped
// with tagger.WithoutBackup (the bulk write-back ops, owner decision D69)
// leaves no .bak-* sibling, while a single-book write-back keeps one when
// create_backups is on. ctx is not used for cancellation here.
func (mfs *Service) WriteBackMetadataForBookContext(ctx context.Context, id string, intent FetchIntent, segmentFilter ...[]string) (int, error) {
	var sf []string
	if len(segmentFilter) > 0 {
		sf = segmentFilter[0]
	}
	releaseBook := mfs.lockBook(id)
	defer releaseBook()
	targetID, releaseCopy, err := mfs.lockLibraryCopy(id, createLibraryCopy, intent, nil)
	if err != nil {
		return 0, err
	}
	defer releaseCopy()
	releasePath, err := mfs.lockWriteTarget(id, targetID, intent)
	if err != nil {
		return 0, err
	}
	defer releasePath()
	return mfs.writeBackForBook(ctx, id, sf, targetID, intent, nil)
}

// writeBackForBook is the single tag-write implementation behind
// WriteBackMetadataForBook, which every apply path (including auto-fetch)
// reaches through FinishApplyFileWork. It used to take fallback overrides for
// the fetch path's own wrapper; auto-fetch now writes what the DB holds, like
// every other apply, so the tags and the row agree.
//
// targetID is the book its caller locked (lockLibraryCopy); the files written
// are that book's, and a book that now resolves elsewhere is an error. A
// retired library COPY is refused for every intent (fileWorkTarget's
// libraryCopyGone, and the sync below). A retired book that is its own target
// is refused with ErrBookRetired when intent is Unattended, by fileWorkTarget,
// the same place that stops the rename and the cover embed; an Interactive
// write-back (the owner's own action on this one book) writes it. The row is
// read outside any store lock (tag writing is file I/O and cannot be held
// under one), so a book retired after that read still has this call's tags
// written.
func (mfs *Service) writeBackForBook(ctx context.Context, id string, segmentFilter []string, targetID string, intent FetchIntent, pt *ApplyPhaseTimings) (int, error) {
	tally := &tagWriteTally{}
	n, err := mfs.writeBackForBookTallied(ctx, id, segmentFilter, targetID, intent, pt, tally, true)
	mfs.recordTagWrite(ctx, id, tally, err)
	return n, err
}

// WriteBackEditedBook writes book id's current metadata into its files after
// someone edited the book's fields. It is WriteBackMetadataForBookContext with
// three differences that fit an edit:
//
//   - it never creates a library copy: correcting a title must not copy a
//     protected book's audio. With no copy there is nothing to write, which is
//     not an error;
//   - it writes the book's own files only, not its version-linked copies,
//     which are books of their own (another narrator's recording, say);
//   - a write-back in which only some files failed is an error too, so the
//     person who made the edit is told.
//
// ctx carries values only (valuesOnly): the client going away does not leave a
// multi-file book half tagged.
func (mfs *Service) WriteBackEditedBook(ctx context.Context, id string, intent FetchIntent) (int, error) {
	ctx = valuesOnly(ctx)
	releaseBook := mfs.lockBook(id)
	defer releaseBook()
	targetID, releaseCopy, err := mfs.lockLibraryCopy(id, existingCopyOnly, intent, nil)
	if err != nil {
		return 0, err
	}
	defer releaseCopy()
	if targetID == "" {
		writeBackLog.Info("edit write-back for book %s skipped: it is under a protected path and has no library copy",
			logger.SanitizeLogValue(id))
		return 0, nil
	}
	releasePath, err := mfs.lockWriteTarget(id, targetID, intent)
	if err != nil {
		return 0, err
	}
	defer releasePath()
	tally := &tagWriteTally{}
	n, err := mfs.writeBackForBookTallied(ctx, id, nil, targetID, intent, nil, tally, false)
	mfs.recordTagWrite(ctx, id, tally, err)
	return n, tally.explain(err)
}

// writeBackForBookTallied is writeBackForBook, reporting each file's result to
// tally (the outcome ledger's input). linkedCopies also writes the book's
// version-linked library copies.
func (mfs *Service) writeBackForBookTallied(ctx context.Context, id string, segmentFilter []string, targetID string, intent FetchIntent, pt *ApplyPhaseTimings, tally *tagWriteTally, linkedCopies bool) (int, error) {
	prepStart := time.Now()
	book, err := mfs.db.GetBookByID(id)
	if err != nil || book == nil {
		return 0, fmt.Errorf("audiobook not found: %s", id)
	}

	// If book is in a protected path, write to the library copy instead.
	// Keep a reference to the original book so we can use its (freshly-updated)
	// metadata for building the tag map, rather than the library copy's stale data.
	originalBook := book
	originalID := id
	libCopy, err := mfs.fileWorkTarget(book, targetID, intent)
	if err != nil {
		return 0, fmt.Errorf("cannot write back: %w", err)
	}
	if libCopy == nil {
		return 0, fmt.Errorf("cannot write back: no library copy for protected book %s", id)
	}
	if libCopy.ID != book.ID {
		// Sync metadata from the original book to the library copy so both
		// DB records stay in sync and the tag map uses current data.
		if err := mfs.syncMetadataToLibraryCopy(originalBook, libCopy); err != nil {
			// Retired after the file job locked it: nothing is written to its
			// row, and no tag to its files. Any other failure leaves the copy's
			// columns stale, and tagging it from them would write the wrong
			// metadata into the audio file, so the write-back stops either way.
			return 0, fmt.Errorf("cannot write back: %w", err)
		}
		book = libCopy
	}

	// --- Resolve author names ---
	// Use the original book's ID for author/narrator lookup since that's where
	// ApplyMetadataCandidate stores the updated associations.
	var authorNames []string
	bookAuthors, err := mfs.db.GetBookAuthors(originalID)
	if err == nil && len(bookAuthors) > 0 {
		for _, ba := range bookAuthors {
			if author, aerr := mfs.db.GetAuthorByID(ba.AuthorID); aerr == nil && author != nil {
				authorNames = append(authorNames, author.Name)
			}
		}
	} else if originalBook.AuthorID != nil {
		if author, aerr := mfs.db.GetAuthorByID(*originalBook.AuthorID); aerr == nil && author != nil {
			authorNames = append(authorNames, author.Name)
		}
	}
	artistStr := strings.Join(authorNames, ", ")

	// --- Resolve narrator names ---
	var narratorNames []string
	bookNarrators, err := mfs.db.GetBookNarrators(originalID)
	if err == nil && len(bookNarrators) > 0 {
		for _, bn := range bookNarrators {
			if narrator, nerr := mfs.db.GetNarratorByID(bn.NarratorID); nerr == nil && narrator != nil {
				narratorNames = append(narratorNames, narrator.Name)
			}
		}
	} else if originalBook.Narrator != nil && *originalBook.Narrator != "" {
		narratorNames = append(narratorNames, *originalBook.Narrator)
	}
	narratorStr := strings.Join(narratorNames, " & ")

	// --- Determine year ---
	// Use original book's year since it has the freshly-applied metadata
	year := 0
	if originalBook.AudiobookReleaseYear != nil && *originalBook.AudiobookReleaseYear > 0 {
		year = *originalBook.AudiobookReleaseYear
	} else if originalBook.PrintYear != nil && *originalBook.PrintYear > 0 {
		year = *originalBook.PrintYear
	}

	// The fields a person emptied: their old values are removed from the files.
	cleared, err := mfs.clearedTagKeys(originalID, originalBook, narratorStr)
	if err != nil {
		return 0, fmt.Errorf("write-back for book %s: %w", book.ID, err)
	}

	opConfig := fileops.OperationConfig{VerifyChecksums: true}

	// --- Collect active book files ---
	bookFiles, bfErr := mfs.db.GetBookFiles(book.ID)
	if bfErr != nil {
		bookFiles = nil
	}
	bookFiles = dedupeBookFilesByPath(book.ID, bookFiles)
	// Filter to non-missing only
	var activeFiles []database.BookFile
	for _, bf := range bookFiles {
		if !bf.Missing {
			activeFiles = append(activeFiles, bf)
		}
	}

	// A file's track number depends on ALL the book's files, so it is decided
	// before the segment filter narrows the list. That takes every file's own
	// number, so the tags are read here, once, and kept for the writes below.
	type fileTags struct {
		track fileTrack
		title string // the record's title, "" when it says nothing about the file
		cur   metadata.Metadata
		err   error
	}
	totalTracks := len(activeFiles)
	tagsOf := make(map[string]*fileTags, totalTracks)
	if totalTracks > 1 {
		read := make([]fileTags, totalTracks)
		paths := make([]string, totalTracks)
		placed := make([]metadata.TagPlacement, totalTracks)
		mfs.runFileWrites(ctx, totalTracks, func(i int) {
			paths[i] = activeFiles[i].FilePath
			if read[i].cur, read[i].err = metadata.ExtractMetadata(paths[i], nil); read[i].err == nil {
				placed[i] = metadata.PlacementFromMetadata(read[i].cur)
			}
		})
		if err := ctx.Err(); err != nil {
			return 0, err // not every file was read
		}
		tracks, incomplete := numberTracks(paths, placed)
		if incomplete {
			trackNumberLog.Warn("book %s (%s) is missing parts: its %d files keep their own track numbers",
				book.ID, logger.SanitizeLogValue(book.Title), totalTracks)
		}
		replaceable := replaceableSegmentTitles(activeFiles, originalBook.Title)
		for i := range activeFiles {
			read[i].track = tracks[i]
			if !replaceable[i] {
				read[i].title = strings.TrimSpace(activeFiles[i].Title)
			}
			tagsOf[activeFiles[i].ID] = &read[i]
		}
	}

	// Apply optional segment/file filter
	if len(segmentFilter) > 0 {
		filterSet := make(map[string]struct{}, len(segmentFilter))
		for _, sid := range segmentFilter {
			filterSet[sid] = struct{}{}
		}
		var filtered []database.BookFile
		for _, bf := range activeFiles {
			if _, ok := filterSet[bf.ID]; ok {
				filtered = append(filtered, bf)
			}
		}
		activeFiles = filtered
		if len(activeFiles) == 0 {
			return 0, fmt.Errorf("write-back for book %s: none of the selected files is a present file of this book", book.ID)
		}
	}

	// Counted from several writers at once (runFileWrites); read back into the
	// plain ints below once every writer has returned.
	var writtenN, skippedN, failedN, matchedN atomic.Int64

	// Embed cover art via TagLib (independent of tag writes — no ordering constraint).
	pt.Since(PhaseTagPrep, prepStart)
	embedStart := time.Now()
	if libroot.Dir() != "" {
		mfs.embedCoverInBookFiles(ctx, book, metadata.CoverPathForBook(libroot.Dir(), book.ID))
	}
	pt.Since(PhaseEmbed, embedStart)

	// PER-FILE WRITES RUN CONCURRENTLY (runFileWrites): the first writer is the
	// one the caller's gate slot already covers, extra writers only take free
	// slots of the process-wide write-back gate and never wait for one. Each
	// file is written by exactly one writer. Until 2026-09-13 this was a plain
	// loop: a 58-file book spent ~15s writing one file after another while the
	// rest of the gate sat idle. Every file is distinct, so the per-path lock
	// held around this whole write (by the caller) still covers each of them.
	tagsStart := time.Now()
	// Use the original book's title for tag content (it has freshly-applied metadata)
	bookTitle := originalBook.Title
	if totalTracks > 1 {
		// Multi-file: write to each file with per-track title and numbering
		pt.AddFiles(len(activeFiles))
		mfs.runFileWrites(ctx, len(activeFiles), func(i int) {
			bf := activeFiles[i]
			own := tagsOf[bf.ID]
			cur, curErr := own.cur, own.err
			generated := "" // a file with no number keeps its title
			if own.track.num > 0 {
				generated = generatedChapterTitle(own.track.num, own.track.total, bookTitle)
			}

			segTitle := generated
			if curErr == nil {
				segTitle = chapterTitleFor(cur.Title, generated, bookTitle)
				if segTitle == "" && lacksTitleTag(bf.FilePath) {
					// cur.Title came from the file name or the album, so there
					// is no title to keep.
					segTitle = cmp.Or(own.title, generated)
				}
			}

			tagMap := mfs.BuildFullTagMap(book, bookTitle, segTitle, artistStr, narratorStr, year, own.track.tag)
			if segTitle == "" {
				// Preserve the file's real per-chapter title.
				delete(tagMap, "title")
			}
			if curErr == nil {
				tagMap = withGuessedTags(bf.FilePath, tagMap, filterTagsAgainst(bf.FilePath, cur, tagMap))
			}
			// curErr != nil keeps the historical safe fallback: write everything.
			tagMap = withClearedTags(bf.FilePath, tagMap, cleared)
			if len(tagMap) == 0 {
				if !mfs.isProtectedPath(bf.FilePath) {
					matchedN.Add(1)
				}
				slog.Debug("write-back file tags already match, skipping", "path", bf.FilePath)
				return
			}
			if mfs.isProtectedPath(bf.FilePath) {
				slog.Debug("skipping write-back for protected file", "path", bf.FilePath)
				skippedN.Add(1)
				return
			}
			if err := mfs.writeFileTagsSafe(ctx, bf.FilePath, tagMap,
				fileops.WriteTagsSafeOptions{BookFileID: bf.ID, Store: mfs.db}, opConfig); errors.Is(err, tagger.ErrProtectedPathWrite) {
				logProtectedWriteSkip(bf.FilePath, err)
				skippedN.Add(1)
			} else if err != nil {
				slog.Warn("write-back failed for file",
					"path", bf.FilePath, "error", err,
					"book_id", book.ID, "book_title", book.Title,
					"book_file_id", bf.ID, "file_index", i+1, "file_count", len(activeFiles),
					"tag_keys", sortedKeys(tagMap))
				failedN.Add(1)
				tally.fail(bf.FilePath, bf.ID, err)
			} else {
				// Log successes as well as failures. Without this the multi-file
				// branch was silent on success while the single-file branch below
				// logged "wrote metadata back to", so the logs showed only
				// failures for multi-file books and it was impossible to tell a
				// working write path from one that never ran at all.
				slog.Info("wrote metadata back to", "path", bf.FilePath)
				writtenN.Add(1)
				tally.ok()
			}
		})
	} else {
		// One file record or none: write to book.FilePath, or, when that is a
		// folder, to the book's own files in it (ownFilesInFolder).
		target, dirFiles, ownErr := mfs.ownFilesInFolder(book, bookFiles, activeFiles, bfErr)
		if ownErr != nil {
			return 0, ownErr
		}
		if mfs.isProtectedPath(target) {
			slog.Debug("skipping write-back for protected path", "path", target)
			skippedN.Add(1)
		} else {
			fullTagMap := mfs.BuildFullTagMap(book, bookTitle, bookTitle, artistStr, narratorStr, year, "")
			// Filter out tags whose current on-disk value already
			// matches the DB state, so a re-run of bulk write-back
			// is near-free when nothing actually changed.
			// filterUnchangedTags covers composer (narrator-sourced
			// in our convention), so the filter no-ops on unchanged
			// books instead of always-writing because of that key.
			// FilterUnchangedTags only READS fullTagMap and returns a new map
			// (filterTagsAgainst), so the concurrent writers below can share it.
			if len(dirFiles) > 0 {
				// book.FilePath is a directory — write to each audio file found inside.
				slog.Info("write-back is a directory; writing to audio file(s) inside", "path", book.FilePath, "file", len(dirFiles))
				pt.AddFiles(len(dirFiles))
				mfs.runFileWrites(ctx, len(dirFiles), func(i int) {
					f := dirFiles[i]
					if mfs.isProtectedPath(f) {
						slog.Debug("skipping write-back for protected file", "value", f)
						skippedN.Add(1)
						return
					}
					fm := withClearedTags(f, FilterUnchangedTags(f, fullTagMap), cleared)
					if len(fm) == 0 {
						matchedN.Add(1)
						slog.Debug("write-back all tags match, skipping", "value", f)
						return
					}
					if err := mfs.writeFileTagsSafe(ctx, f, fm, mfs.bookFileWriteOpts(f), opConfig); errors.Is(err, tagger.ErrProtectedPathWrite) {
						logProtectedWriteSkip(f, err)
						skippedN.Add(1)
					} else if err != nil {
						slog.Warn("write-back failed for file",
							"path", f, "error", err,
							"book_id", book.ID, "book_title", book.Title,
							"tag_keys", sortedKeys(fm))
						failedN.Add(1)
						tally.fail(f, "", err)
					} else {
						slog.Info("wrote metadata back to", "path", f)
						writtenN.Add(1)
						tally.ok()
					}
				})
			} else {
				pt.AddFiles(1)
				fm := withClearedTags(target, FilterUnchangedTags(target, fullTagMap), cleared)
				if len(fm) == 0 {
					matchedN.Add(1)
					slog.Debug("write-back all tags match, skipping", "path", target)
				} else if err := mfs.writeFileTagsSafe(ctx, target, fm, mfs.bookFileWriteOpts(target), opConfig); errors.Is(err, tagger.ErrProtectedPathWrite) {
					logProtectedWriteSkip(target, err)
					skippedN.Add(1)
				} else if err != nil {
					slog.Warn("write-back failed for file",
						"path", target, "error", err,
						"book_id", book.ID, "book_title", book.Title,
						"tag_keys", sortedKeys(fm))
					failedN.Add(1)
					tally.fail(target, "", err)
				} else {
					writtenN.Add(1)
					tally.ok()
				}
			}
		}
	}
	pt.Since(PhaseTags, tagsStart)
	writtenCount := int(writtenN.Load())
	skippedProtected := int(skippedN.Load())
	failedCount := 0 // sibling failures below; the per-file ones are added at the end

	dbPostStart := time.Now()
	// --- Write to version-linked copies in the library folder ---
	if linkedCopies && book.VersionGroupID != nil && *book.VersionGroupID != "" && libroot.Dir() != "" {
		siblings, sibOK := mfs.versionGroupSiblings(book, "write-back to version-linked copies")
		if sibOK {
			for _, sib := range siblings {
				if ctx.Err() != nil {
					break
				}
				if sib.ID == book.ID {
					continue // already written above
				}
				if !pathUnderRoot(sib.FilePath, libroot.Dir()) {
					continue // only write to library copies, leave import copies alone
				}
				if mfs.isProtectedPath(sib.FilePath) {
					skippedProtected++ // left alone on purpose: counted, not silent
					continue
				}
				if fi, statErr := os.Stat(sib.FilePath); statErr == nil && fi.IsDir() {
					// A multi-file copy is a folder, which no tag writer can
					// open. Until 2026-12-22 it was tried, and the failure
					// kept this book marked as not yet written, so the nightly
					// write-back took it up again every night.
					writeBackLog.Debug("write-back for book %s: linked copy %s is a folder; its files are not written from here",
						logger.SanitizeLogValue(book.ID), logger.SanitizeLogValue(sib.ID))
					continue
				}
				tagMap := mfs.BuildTagMap(bookTitle, bookTitle, artistStr, narratorStr, year, "")
				setGenreTag(tagMap, originalBook)
				tagMap = withClearedTags(sib.FilePath, FilterUnchangedTags(sib.FilePath, tagMap), linkedCopyCleared(cleared))
				if len(tagMap) == 0 {
					continue // tags already match, nothing to write
				}
				// Same guarded write as the book's own files: a sibling under a
				// protected directory inside RootDir is refused, not rewritten.
				if err := mfs.writeFileTagsSafe(ctx, sib.FilePath, tagMap, mfs.bookFileWriteOpts(sib.FilePath), opConfig); errors.Is(err, tagger.ErrProtectedPathWrite) {
					logProtectedWriteSkip(sib.FilePath, err)
					skippedProtected++
				} else if err != nil {
					slog.Warn("write-back failed for version-linked", "path", sib.FilePath, "error", err)
					failedCount++
					tally.fail(sib.FilePath, "", err)
				} else {
					writtenCount++
					tally.ok()
					slog.Info("wrote metadata to version-linked copy", "path", sib.FilePath)
				}
			}
		}
	}

	// --- Record history entry ---
	now := time.Now()
	summaryVal := fmt.Sprintf("%q (wrote %d file(s))", book.Title, writtenCount)
	summaryJSON := jsonEncodeString(summaryVal)
	record := &database.MetadataChangeRecord{
		BookID:     book.ID,
		Field:      "write_back",
		NewValue:   &summaryJSON,
		ChangeType: "write-back",
		Source:     "manual",
		ChangedAt:  now,
	}
	if err := mfs.db.RecordMetadataChange(record); err != nil {
		slog.Warn("failed to record write-back history for", "id", book.ID, "error", err)
	}
	// Dual-write to unified activity log (Task 16: tag_write)
	if mfs.activityService != nil && writtenCount > 0 {
		_ = mfs.activityService.Record(database.ActivityEntry{
			Tier:    "change",
			Type:    "tag_write",
			Level:   "info",
			Source:  "background",
			BookID:  book.ID,
			Summary: fmt.Sprintf("Wrote tags to %d file(s) for %s", writtenCount, book.Title),
		})
	}

	// Acknowledge the snapshot we read, never a newer edit committed during
	// file I/O. An unchanged file counts only after actual tag comparison.
	failedCount += int(failedN.Load())
	if len(segmentFilter) == 0 && ctx.Err() == nil {
		if err := acknowledgeTags(mfs.db, book.ID, originalID, prepStart, writtenCount, int(matchedN.Load()), failedCount, skippedProtected); err != nil {
			return writtenCount, err
		}
	}
	if writtenCount > 0 {
		// Flag for rescan so the next incremental scan re-reads the updated tags.
		// Not fatal to the write-back (the tags are already on disk), but a
		// lost flag means the next incremental scan keeps the pre-write tags,
		// so it is logged rather than discarded.
		if err := mfs.db.MarkNeedsRescan(book.ID); err != nil {
			writeBackLog.Warn("write-back for book %s: could not flag it for rescan; the next incremental scan will not re-read its new tags: %v",
				logger.SanitizeLogValue(book.ID), err)
		}
	}

	if skippedProtected > 0 || failedCount > 0 {
		// writtenCount already excludes skips; it used to be logged as
		// writtenCount-skippedProtected, under-reporting the files written.
		writeBackLog.Info("write-back for book %s wrote %d file(s), skipped %d protected file(s), %d failed",
			logger.SanitizeLogValue(book.ID), writtenCount, skippedProtected, failedCount)
	}

	pt.Since(PhaseDBPost, dbPostStart)
	// Every write that was attempted failed: that is a failed write-back, not
	// a success with zero files. Until 2026-09-14 it returned nil, so callers
	// counted the book written (and batch save stamped last_written_at).
	if failedCount > 0 && writtenCount == 0 {
		return 0, fmt.Errorf("write-back for book %s: %d file write(s) failed and none succeeded", book.ID, failedCount)
	}
	// Canceled part-way (runFileWrites stops starting files): the book's
	// remaining files were never written, so this is not a written book.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return writtenCount, fmt.Errorf("write-back for book %s stopped after %d file(s): %w", book.ID, writtenCount, ctxErr)
	}
	return writtenCount, nil
}

// dropProtectedRenameEntries removes every rename entry whose source lies
// under a protected (iTunes/import) tree, warning for each. The embed and tag
// legs already skipped such files one path at a time; the rename leg trusted
// the book-level check alone and handed every book_file row to RenameFiles, so
// a library copy with one row still pointing into the iTunes tree had that
// iTunes file moved.
func (mfs *Service) dropProtectedRenameEntries(bookID string, entries []FileRenameEntry) []FileRenameEntry {
	kept := make([]FileRenameEntry, 0, len(entries))
	for _, e := range entries {
		if mfs.isProtectedPath(e.SourcePath) {
			slog.Warn("apply rename: leaving a file under a protected path where it is",
				"book_id", logger.SanitizeLogValue(bookID), "protected_path", logger.SanitizeLogValue(e.SourcePath))
			continue
		}
		kept = append(kept, e)
	}
	return kept
}

// ownFilesInFolder resolves what a write-back of a book with at most one
// present file record writes: target alone, or files when target is a folder
// with no record to name the book's files.
//
// A folder can hold other books' files too, so it is never taken as the list
// of this book's files when the records say otherwise:
//
//   - one record: that file, and nothing else in the folder. Until 2026-12-22
//     every audio file in the folder got this book's tags, and two books
//     sharing a folder rewrote each other's files on every write-back;
//   - records that are all missing, or unreadable: an error, because which
//     files are the book's is not known;
//   - no records at all: the folder's files, less those another book or a
//     retired version records.
//
// active is rows without the missing ones, after any segment filter.
func (mfs *Service) ownFilesInFolder(book *database.Book, rows, active []database.BookFile, rowsErr error) (target string, files []string, err error) {
	if fi, statErr := os.Stat(book.FilePath); statErr != nil || !fi.IsDir() {
		return book.FilePath, nil, nil
	}
	switch {
	case rowsErr != nil:
		return "", nil, fmt.Errorf("write-back for book %s: its path is a folder and its file records could not be read: %w", book.ID, rowsErr)
	case len(active) == 1:
		return active[0].FilePath, nil, nil
	case len(rows) > 0:
		return "", nil, fmt.Errorf("write-back for book %s: its path is a folder and all %d of its recorded files are missing", book.ID, len(rows))
	}
	for _, f := range AudioFilesInDir(book.FilePath) {
		held, rowErr := mfs.db.BookFilesAtPath(f)
		if rowErr != nil {
			return "", nil, fmt.Errorf("write-back for book %s: could not check which book owns %s: %w", book.ID, f, rowErr)
		}
		if i := slices.IndexFunc(held, func(r database.BookFile) bool { return r.Retired || r.BookID != book.ID }); i >= 0 {
			writeBackLog.Info("write-back for book %s leaves %s alone: it is recorded on book %s (retired version: %t)",
				logger.SanitizeLogValue(book.ID), logger.SanitizeLogValue(f), logger.SanitizeLogValue(held[i].BookID), held[i].Retired)
			continue
		}
		files = append(files, f)
	}
	if len(files) == 0 {
		return "", nil, fmt.Errorf("write-back for book %s: its path is a folder with no audio file of its own", book.ID)
	}
	return book.FilePath, files, nil
}

// acknowledgeTags is called only for a whole-book operation. A successful
// comparison is evidence even when the writer had nothing to change.
func acknowledgeTags(db interface{ SetLastWrittenAt(string, time.Time) error }, target, original string, at time.Time, written, matched, failed, protected int) error {
	if failed != 0 || protected != 0 || written+matched == 0 {
		return nil
	}
	if err := db.SetLastWrittenAt(target, at); err != nil {
		return fmt.Errorf("acknowledge tag write: %w", err)
	}
	if target != original {
		return db.SetLastWrittenAt(original, at)
	}
	return nil
}
