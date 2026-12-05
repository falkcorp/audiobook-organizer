// file: internal/chapterreview/review.go
// version: 1.0.0
// guid: b47e2c90-1d6a-4f83-9e5b-72a0c8d1f354
// last-edited: 2026-12-03

// Package chapterreview builds the list of books whose chapters need a human's
// eye: the ones that only have the per-file fallback, the ones whose stored
// "embedded" markers are not chapters, and the ones whose detected or provider
// set failed verification.
//
// It is DERIVED from the library and the chapter table on every call rather
// than fed by a producer. The population that matters most, a book with no
// stored chapters, has no write event to hook: the ABS mapper synthesizes its
// chapters at read time. A produced queue would also be empty until some op ran,
// which is how "visible, not silent" fails. The one thing that cannot be derived,
// a refused set, is a chapters.refused review item (database.ReviewKindChaptersRefused).
//
// COST. One derivation reads the whole library, with four bulk reads and no
// per-book round trip: the book rows (ListBookSearchRows), the book-file rows
// (GetAllBookFilesCore), the active-version index (ActiveVersionIDs), and a single
// prefix iterator over the chapter table (ScanChapterSets) whose per-set work is a JSON decode and a title check. That
// is still O(library) per derivation, and the route is reachable by every request,
// so Index (index.go) caches the derived rows keyed on the chapter-table and
// listing generations, with at most one derivation in flight. A request then costs no
// derivation and no sort: the cached table (table.go) keeps one pre-sorted order
// per sort key and pre-lowered search text, so an unfiltered page is a slice of an
// order and a filtered request is one linear pass over it. Nothing in Derive is
// per-item blocking work, so there is no worker pool to size; the bulk readers are
// what make one unnecessary.
package chapterreview

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strings"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/chaptersource"
)

// Review reasons. A book can carry more than one (a refused set usually sits on
// top of the synthesized fallback).
const (
	// ReasonSynthesized: the book's chapters are the per-file fallback, either
	// stored as such or not stored at all (the mapper synthesizes them on read).
	ReasonSynthesized = "synthesized"
	// ReasonFakeMarkers: a stored embedded (or legacy) set whose markers are not
	// chapters: a regular "Track N" grid, malformed spans, or an empty set
	// (chaptersource.ReasonFakeGrid, ReasonMalformedSpans, ReasonEmpty).
	ReasonFakeMarkers = "fake_markers"
	// ReasonSingleChapter: a stored embedded (or legacy) set that is one chapter
	// (usually the whole book), which cannot be navigated. Its own reason because
	// the fix differs from a fake grid: nothing to retitle, boundaries to find.
	ReasonSingleChapter = "single_chapter"
	// ReasonNeedsTitles: a stored embedded (or legacy) set with real boundaries
	// and placeholder titles ("Track 03"). The boundaries are kept; only the
	// titles need replacing. The set is NOT replaced on the ladder.
	ReasonNeedsTitles = "needs_titles"
	// ReasonCoverage: a stored set on a MULTI-file book whose last chapter ends
	// well short of (or past) the total duration of the book's live files: the
	// chapters stop where an earlier file set stopped, or run on past the audio
	// that is left. The usual cause is a file added to (or retired from) a book
	// after its chapters were written, e.g. an embedded single-file m4b that later
	// gained a second file. Only claimed when every live file has a known duration.
	ReasonCoverage = "coverage_mismatch"
	// ReasonLegacyUnverified: a stored set with no recorded source (a row written
	// before provenance existed) on a multi-file book that does not have the
	// per-file synthesis shape. Nothing says what wrote it: it may be real chapters
	// from a file that has since been joined by others, a set a person edited, or a
	// per-file set whose files were retired afterwards. It is listed rather than
	// judged so it cannot drop out of the queue unseen when its markers read as real
	// and its durations happen to cover the files.
	ReasonLegacyUnverified = "legacy_unverified"
	// ReasonRefused: a detected or provider set failed verification and was not
	// stored; a chapters.refused review item holds it.
	ReasonRefused = "refused"
)

// Reasons lists every reason, in display order.
var Reasons = []string{ReasonSynthesized, ReasonFakeMarkers, ReasonSingleChapter, ReasonNeedsTitles, ReasonCoverage, ReasonLegacyUnverified, ReasonRefused}

// Coverage tolerance: a set covers its book when its last chapter ends within the
// larger of CoverageToleranceFloorSec and CoverageToleranceFraction of the total
// duration of the book's live files. Chapter tables round, a re-probe moves a file's
// duration by a second or two, and a trailing credits gap is normal.
const (
	CoverageToleranceFloorSec = 30.0
	CoverageToleranceFraction = 0.02
)

// File-count filters.
const (
	FilesSingle = "single"
	FilesMulti  = "multi"
)

// Sort keys.
const (
	SortTitle    = "title"
	SortDuration = "duration"
	SortFiles    = "files"
)

// StoredNone is StoredSource for a book with no stored chapter set.
const StoredNone = "none"

// Library is the bulk read side of the store the queue needs.
type Library interface {
	ListBookSearchRows() ([]database.BookSearchRow, error)
	GetAllBookFilesCore() ([]database.BookFileCore, error)
}

// Reviews lists review items; the refusal rows come from here.
type Reviews interface {
	ListReviewItems(filter database.ReviewFilter) ([]database.ReviewItem, int, error)
}

// Deps are the readers Derive needs. Sets is a capability that a non-Pebble
// store may not have; Derive refuses rather than report an empty queue.
type Deps struct {
	Library Library
	Sets    database.ChapterSetScanner
	Reviews Reviews
}

// Query selects and pages the queue. Zero values mean "no filter".
type Query struct {
	Reason string // one of Reasons, or "" for any
	Files  string // FilesSingle, FilesMulti, or ""
	Search string // case-insensitive substring of title or author
	Sort   string // SortTitle (default), SortDuration, SortFiles
	Desc   bool
	Offset int
	Limit  int // 0 means every matching row
}

// Row is one book in the queue.
type Row struct {
	BookID string `json:"book_id"`
	Title  string `json:"title"`
	Author string `json:"author,omitempty"`

	// Reasons is why the book is listed, in Reasons order.
	Reasons []string `json:"reasons"`

	// StoredSource is the source recorded on the stored set: a chaptersource
	// value, chaptersource.Unknown for a legacy row, or StoredNone.
	StoredSource string `json:"stored_source"`
	// EffectiveSource is what the player is actually showing: StoredSource, or
	// "synthesized" when the set is a legacy per-file set (inferred) or there is
	// no stored set at all.
	EffectiveSource    string `json:"effective_source"`
	StoredChapterCount int    `json:"stored_chapter_count"`
	// StoredEndSec is the end of the stored set's last chapter, in seconds; compare
	// it with DurationSec to see what ReasonCoverage saw. Zero with no stored set.
	StoredEndSec float64 `json:"stored_end_sec"`
	// MarkersReason is the chaptersource.Reason* token behind ReasonFakeMarkers,
	// ReasonSingleChapter or ReasonNeedsTitles.
	MarkersReason string `json:"markers_reason,omitempty"`

	FileCount   int `json:"file_count"`
	DurationSec int `json:"duration_sec"`

	// Refusal is set with ReasonRefused.
	Refusal *Refusal `json:"refusal,omitempty"`
}

// Refusal summarizes a chapters.refused review item.
type Refusal struct {
	ReviewItemID    string `json:"review_item_id"`
	AttemptedSource string `json:"attempted_source"`
	Reason          string `json:"reason"`
	RefusedAt       string `json:"refused_at,omitempty"`
}

// Result is one page plus the totals the UI needs.
type Result struct {
	Rows []Row
	// Total is the number of rows matching the whole query, before paging.
	Total int
	// Counts is the number of matching rows per reason, computed with the
	// Files and Search filters applied but NOT the Reason filter, so the
	// chips for the other reasons stay meaningful while one is selected. A
	// book with two reasons counts under both.
	Counts map[string]int
}

// setSummary is what survives the chapter-table walk for one book.
type setSummary struct {
	source  string // database.ChapterSetSource: effective, Unknown for legacy or disagreeing rows
	count   int
	endSec  float64 // the largest chapter end: where the set stops
	verdict chaptersource.Verdict
	// onePerFile is set only for a source-less (legacy) set on a multi-file book:
	// true when it has the shape the scanner's per-file synthesis writes (one
	// chapter per live file, each titled as a file or matching its duration).
	onePerFile bool
}

// validate reports a Deps that cannot derive the queue.
func (d Deps) validate() error {
	if d.Library == nil || d.Reviews == nil {
		return fmt.Errorf("chapter review: library and review readers are required")
	}
	if d.Sets == nil {
		// Not a zero result: an empty queue from a store that cannot be read
		// is indistinguishable from a library with nothing to review.
		return fmt.Errorf("chapter review: the store cannot scan chapter sets")
	}
	return nil
}

// bookFiles is what Derive keeps of one book's live audio files: not retired, and
// either unversioned or of the book's active version (an alternate version's files
// are not what the book plays).
type bookFiles struct {
	count       int
	durationSec int     // sum of the known durations
	unknownDur  int     // live files with no measured duration
	idx         []int32 // indexes into the book-file slice
}

// Derive builds every row of the queue, unfiltered and unsorted: each book with
// at least one reason. It is the expensive half of a request: Index caches it,
// and Select cuts a page out of it.
func Derive(ctx context.Context, d Deps) ([]Row, error) {
	if err := d.validate(); err != nil {
		return nil, err
	}
	// The files are read first: a legacy set is judged against its book's files
	// while the chapter table is walked, so the walk never has to keep a set.
	files, err := d.Library.GetAllBookFilesCore()
	if err != nil {
		return nil, fmt.Errorf("chapter review: read book files: %w", err)
	}
	active, err := d.Sets.ActiveVersionIDs()
	if err != nil {
		return nil, fmt.Errorf("chapter review: read active versions: %w", err)
	}
	byBook := make(map[string]*bookFiles)
	for i := range files {
		f := &files[i]
		if f.Retired {
			continue
		}
		// A book keeps the files of every version it has (an m4b and an alternate
		// mp3 set, say): counting them all would double its file count and duration
		// and make a coverage claim against audio that is not one listening. A book
		// with no active version cannot be told apart, so all its files count.
		if want := active[f.BookID]; want != "" && f.VersionID != "" && f.VersionID != want {
			continue
		}
		t := byBook[f.BookID]
		if t == nil {
			t = &bookFiles{}
			byBook[f.BookID] = t
		}
		t.count++
		t.idx = append(t.idx, int32(i))
		if f.Duration != nil && *f.Duration > 0 {
			t.durationSec += *f.Duration
		} else {
			t.unknownDur++
		}
	}

	sets := make(map[string]setSummary)
	if err := d.Sets.ScanChapterSets(func(bookID string, chapters []database.Chapter) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		spans := make([]chaptersource.Span, len(chapters))
		end := 0.0
		for i, c := range chapters {
			spans[i] = chaptersource.Span{StartSec: c.StartSec, EndSec: c.EndSec, Title: c.Title}
			end = max(end, c.EndSec)
		}
		sum := setSummary{source: database.ChapterSetSource(chapters), count: len(chapters), endSec: end, verdict: chaptersource.ClassifyEmbedded(spans)}
		if bf := byBook[bookID]; sum.source == chaptersource.Unknown && bf != nil && bf.count > 1 {
			sum.onePerFile = isOnePerFile(chapters, files, bf.idx)
		}
		sets[bookID] = sum
		return nil
	}); err != nil {
		return nil, fmt.Errorf("chapter review: scan chapter sets: %w", err)
	}

	refusals, err := pendingRefusals(d.Reviews)
	if err != nil {
		return nil, err
	}

	books, err := d.Library.ListBookSearchRows()
	if err != nil {
		return nil, fmt.Errorf("chapter review: read books: %w", err)
	}

	var rows []Row
	for _, b := range books {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		bf, ok := byBook[b.ID]
		if !ok || bf.count == 0 {
			continue // no audio files: there is nothing to put chapters on
		}
		row := classify(b, *bf, sets, refusals)
		if len(row.Reasons) == 0 {
			continue
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// isOnePerFile reports whether chapters have the shape the scanner's per-file
// synthesis writes for the book whose live files are files[idx]: one chapter per
// file. Either of two tests establishes it, because each has a blind spot the other
// covers:
//
//   - By title: each chapter is titled with a distinct file's title, file name, name
//     without its extension, or the name the file was imported under
//     (scanner.chaptersAreOnePerFile's rule, which that package cannot export here,
//     plus OriginalFilename). The titles were fixed when the set was written, and an
//     organize move or a tag write-back changes a file's path and title afterwards,
//     which is what OriginalFilename and the second test are for.
//   - By length: every live file has a measured duration and the chapters' lengths
//     are the files' durations, as sets, within a second or two. This one does not
//     read a name at all.
//
// Files and chapters are paired as sets, not by position: GetAllBookFilesCore does
// not return a book's files in track order. The title pairing is a bipartite
// matching, so two files that share a name cannot make a correct set fail.
func isOnePerFile(chapters []database.Chapter, files []database.BookFileCore, idx []int32) bool {
	if len(chapters) != len(idx) {
		return false
	}
	return titlesMatchFiles(chapters, files, idx) || lengthsMatchFiles(chapters, files, idx)
}

func titlesMatchFiles(chapters []database.Chapter, files []database.BookFileCore, idx []int32) bool {
	matches := func(title string, f *database.BookFileCore) bool {
		if f.Title != "" && title == f.Title {
			return true
		}
		for _, path := range []string{f.FilePath, f.OriginalFilename} {
			if path == "" {
				continue
			}
			base := filepath.Base(path)
			if title == base || title == strings.TrimSuffix(base, filepath.Ext(base)) {
				return true
			}
		}
		return false
	}
	// owner[j] is the chapter currently paired with file j, or -1.
	owner := make([]int, len(idx))
	for j := range owner {
		owner[j] = -1
	}
	var try func(c int, seen []bool) bool
	try = func(c int, seen []bool) bool {
		for j, fi := range idx {
			if seen[j] || !matches(chapters[c].Title, &files[fi]) {
				continue
			}
			seen[j] = true
			if owner[j] < 0 || try(owner[j], seen) {
				owner[j] = c
				return true
			}
		}
		return false
	}
	for c := range chapters {
		if !try(c, make([]bool, len(idx))) {
			return false
		}
	}
	return true
}

// lengthsMatchFiles reports whether the chapters' lengths equal the files'
// durations as sorted lists, each within the larger of one percent and two seconds
// (the chapter table keeps fractions, the file row whole seconds). It claims
// nothing when any file has no measured duration.
func lengthsMatchFiles(chapters []database.Chapter, files []database.BookFileCore, idx []int32) bool {
	lengths := make([]float64, len(chapters))
	durs := make([]float64, len(idx))
	for i, c := range chapters {
		lengths[i] = c.EndSec - c.StartSec
	}
	for j, fi := range idx {
		d := files[fi].Duration
		if d == nil || *d <= 0 {
			return false
		}
		durs[j] = float64(*d)
	}
	slices.Sort(lengths)
	slices.Sort(durs)
	for i := range durs {
		if math.Abs(lengths[i]-durs[i]) > max(2.0, 0.01*durs[i]) {
			return false
		}
	}
	return true
}

// Select filters, counts, sorts and pages derived rows. It builds a fresh table
// (table.go) of rows on every call, so it is for one-off use over rows nobody else
// holds; a server answers from Index, which builds the table once per derivation.
// It does not modify rows and the Rows it returns are copies of the structs; the
// slices and Refusal inside them are shared with rows and must be treated as
// read-only.
func Select(rows []Row, q Query) Result {
	return newTable(rows).Select(q)
}

// classify decides which reasons apply to one book. bf has at least one file.
func classify(b database.BookSearchRow, bf bookFiles, sets map[string]setSummary, refusals map[string]Refusal) Row {
	row := Row{
		BookID:       b.ID,
		Title:        b.Title,
		Author:       b.AuthorName,
		FileCount:    bf.count,
		DurationSec:  bf.durationSec,
		StoredSource: StoredNone,
		Reasons:      []string{},
	}
	set, stored := sets[b.ID]
	switch {
	case !stored:
		row.EffectiveSource = chaptersource.Synthesized
		row.Reasons = append(row.Reasons, ReasonSynthesized)
	default:
		row.StoredChapterCount = set.count
		row.StoredEndSec = set.endSec
		row.StoredSource = set.source
		row.EffectiveSource = row.StoredSource
		switch {
		case row.StoredSource == chaptersource.Synthesized:
			row.Reasons = append(row.Reasons, ReasonSynthesized)
		case row.StoredSource == chaptersource.Unknown && set.onePerFile:
			// A set with no recorded source that has the per-file synthesis shape on
			// a multi-file book (one chapter per live file, each titled as a file) is
			// the scanner's synthesis. This is a SHAPE test, not an assumption about
			// the writers: a set of another shape on a multi-file book is real, e.g.
			// an embedded m4b's chapters on a book that later gained a file
			// (scanner.resynthesizeChaptersAfterAppend keeps a set it did not
			// synthesize), or one a person edited. It is judged like any other legacy
			// set below, and ReasonCoverage catches the files it does not reach.
			row.EffectiveSource = chaptersource.Synthesized
			row.Reasons = append(row.Reasons, ReasonSynthesized)
		case row.StoredSource == chaptersource.Embedded || row.StoredSource == chaptersource.Unknown:
			if reason := markersReason(set.verdict); reason != "" {
				row.MarkersReason = set.verdict.Reason
				row.Reasons = append(row.Reasons, reason)
			}
		}
		if coverageMismatch(set.endSec, bf) {
			row.Reasons = append(row.Reasons, ReasonCoverage)
		}
		if set.source == chaptersource.Unknown && bf.count > 1 && !set.onePerFile {
			row.Reasons = append(row.Reasons, ReasonLegacyUnverified)
		}
	}
	// A refusal only counts while the book has no accepted authoritative set
	// that supersedes it: a detected or provider set, or a real embedded one.
	if ref, ok := refusals[b.ID]; ok && !acceptedSet(row, set, stored) {
		r := ref
		row.Refusal = &r
		row.Reasons = append(row.Reasons, ReasonRefused)
	}
	return row
}

// coverageMismatch reports whether a stored set on a multi-file book stops
// short of, or runs past, the audio the book now has. It makes no claim for a
// single-file book (a trailing credits chapter is normal there, and the file is
// the chapter table's own source), or when any live file has no measured duration
// (the total is then a lower bound and the comparison would flag every such book).
func coverageMismatch(endSec float64, bf bookFiles) bool {
	if bf.count < 2 || bf.unknownDur > 0 || bf.durationSec <= 0 {
		return false
	}
	total := float64(bf.durationSec)
	tol := max(CoverageToleranceFloorSec, CoverageToleranceFraction*total)
	return math.Abs(endSec-total) > tol
}

// markersReason maps a chaptersource verdict on a stored embedded (or legacy)
// set to the queue reason it earns, or "" for a set that needs nothing. A single
// chapter and a fake grid are different problems, and a set with real boundaries
// and placeholder titles is a third (the boundaries stay).
func markersReason(v chaptersource.Verdict) string {
	switch {
	case !v.Real && v.Reason == chaptersource.ReasonSingleChapter:
		return ReasonSingleChapter
	case !v.Real:
		return ReasonFakeMarkers
	case v.Reason == chaptersource.ReasonPlaceholderTitles:
		return ReasonNeedsTitles
	}
	return ""
}

// acceptedSet reports whether the book has a stored set the pipeline would
// accept: a detected or provider set, or an embedded one that passes the rule.
func acceptedSet(row Row, set setSummary, stored bool) bool {
	if !stored || !chaptersource.Authoritative(row.StoredSource) {
		return false
	}
	if row.StoredSource == chaptersource.Embedded {
		// Embedded is authoritative only when the markers are a real chapter list.
		return set.verdict.Real
	}
	return true
}

// pendingRefusals reads the pending chapters.refused items, keyed by book ID.
// It pages the review store because a zero limit means 50 there.
func pendingRefusals(r Reviews) (map[string]Refusal, error) {
	const page = 1000
	out := map[string]Refusal{}
	for offset := 0; ; offset += page {
		items, total, err := r.ListReviewItems(database.ReviewFilter{
			Kind:   database.ReviewKindChaptersRefused,
			Status: database.ReviewStatusPending,
			Limit:  page,
			Offset: offset,
		})
		if err != nil {
			return nil, fmt.Errorf("chapter review: list refusals: %w", err)
		}
		for _, it := range items {
			var p database.ChapterRefusalPayload
			if err := json.Unmarshal([]byte(it.Payload), &p); err != nil || p.BookID == "" {
				// Undecodable payload: the item still names its book in FolderRef.
				p = database.ChapterRefusalPayload{BookID: it.FolderRef, Reason: "unreadable_payload"}
			}
			ref := Refusal{ReviewItemID: it.ID, AttemptedSource: p.AttemptedSource, Reason: p.Reason}
			if !p.RefusedAt.IsZero() {
				ref.RefusedAt = p.RefusedAt.UTC().Format("2006-01-02T15:04:05Z")
			}
			out[p.BookID] = ref
		}
		if offset+len(items) >= total || len(items) == 0 {
			return out, nil
		}
	}
}
