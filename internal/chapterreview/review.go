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
// COST. One derivation reads the whole library, with three bulk reads and no
// per-book round trip: the book rows (ListBookSearchRows), the book-file rows
// (GetAllBookFilesCore), and a single prefix iterator over the chapter table
// (ScanChapterSets) whose per-set work is a JSON decode and a title check. That
// is still O(library) per derivation, and the route is reachable by every request,
// so Index (index.go) caches the derived rows keyed on the chapter-table
// generation, behind singleflight: a page or filter request is then a slice of the
// cached list. Nothing in Derive is per-item blocking work, so there is no worker
// pool to size; the bulk readers are what make one unnecessary.
package chapterreview

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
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
	// ReasonRefused: a detected or provider set failed verification and was not
	// stored; a chapters.refused review item holds it.
	ReasonRefused = "refused"
)

// Reasons lists every reason, in display order.
var Reasons = []string{ReasonSynthesized, ReasonFakeMarkers, ReasonSingleChapter, ReasonNeedsTitles, ReasonRefused}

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
	verdict chaptersource.Verdict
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

// Derive builds every row of the queue, unfiltered and unsorted: each book with
// at least one reason. It is the expensive half of a request: Index caches it,
// and Select cuts a page out of it.
func Derive(ctx context.Context, d Deps) ([]Row, error) {
	if err := d.validate(); err != nil {
		return nil, err
	}
	sets := make(map[string]setSummary)
	if err := d.Sets.ScanChapterSets(func(bookID string, chapters []database.Chapter) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		spans := make([]chaptersource.Span, len(chapters))
		for i, c := range chapters {
			spans[i] = chaptersource.Span{StartSec: c.StartSec, EndSec: c.EndSec, Title: c.Title}
		}
		sets[bookID] = setSummary{source: database.ChapterSetSource(chapters), count: len(chapters), verdict: chaptersource.ClassifyEmbedded(spans)}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("chapter review: scan chapter sets: %w", err)
	}

	refusals, err := pendingRefusals(d.Reviews)
	if err != nil {
		return nil, err
	}

	files, err := d.Library.GetAllBookFilesCore()
	if err != nil {
		return nil, fmt.Errorf("chapter review: read book files: %w", err)
	}
	type fileTotals struct{ count, durationSec int }
	byBook := make(map[string]fileTotals)
	for i := range files {
		f := &files[i]
		if f.Retired {
			continue
		}
		t := byBook[f.BookID]
		t.count++
		if f.Duration != nil {
			t.durationSec += *f.Duration
		}
		byBook[f.BookID] = t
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
		ft, ok := byBook[b.ID]
		if !ok || ft.count == 0 {
			continue // no audio files: there is nothing to put chapters on
		}
		row := classify(b, ft.count, ft.durationSec, sets, refusals)
		if len(row.Reasons) == 0 {
			continue
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// Select filters, counts, sorts and pages derived rows. It does not modify rows
// (an Index shares one slice between concurrent requests) and the Rows it returns
// are copies of the structs; the slices and Refusal inside them are shared and
// must be treated as read-only.
func Select(rows []Row, q Query) Result {
	needle := strings.ToLower(strings.TrimSpace(q.Search))
	counts := map[string]int{}
	var picked []Row
	for i := range rows {
		row := &rows[i]
		if q.Files == FilesSingle && row.FileCount != 1 || q.Files == FilesMulti && row.FileCount < 2 {
			continue
		}
		if needle != "" && !strings.Contains(strings.ToLower(row.Title), needle) &&
			!strings.Contains(strings.ToLower(row.Author), needle) {
			continue
		}
		for _, r := range row.Reasons {
			counts[r]++
		}
		if q.Reason != "" && !slices.Contains(row.Reasons, q.Reason) {
			continue
		}
		picked = append(picked, *row)
	}

	sortRows(picked, q.Sort, q.Desc)
	total := len(picked)
	start := min(max(q.Offset, 0), total)
	end := total
	if q.Limit > 0 {
		end = min(start+q.Limit, total)
	}
	return Result{Rows: picked[start:end], Total: total, Counts: counts}
}

// classify decides which reasons apply to one book. fileCount is at least 1.
func classify(b database.BookSearchRow, fileCount, durationSec int, sets map[string]setSummary, refusals map[string]Refusal) Row {
	row := Row{
		BookID:       b.ID,
		Title:        b.Title,
		Author:       b.AuthorName,
		FileCount:    fileCount,
		DurationSec:  durationSec,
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
		row.StoredSource = set.source
		row.EffectiveSource = row.StoredSource
		switch {
		case row.StoredSource == chaptersource.Synthesized:
			row.Reasons = append(row.Reasons, ReasonSynthesized)
		case row.StoredSource == chaptersource.Unknown && fileCount > 1:
			// A set with no recorded source on a MULTI-file book is the scanner's
			// per-file synthesis. No writer has ever stored anything else on a
			// multi-file book: the embedded probe (scan and chapters backfill) runs
			// on single-file books only, and the detector and provider fetch that
			// would write the other sources did not exist before provenance did. So
			// the set's chapter count is not needed to tell (it drifts when files
			// are added or retired after the set was written).
			row.EffectiveSource = chaptersource.Synthesized
			row.Reasons = append(row.Reasons, ReasonSynthesized)
		case row.StoredSource == chaptersource.Embedded || row.StoredSource == chaptersource.Unknown:
			if reason := markersReason(set.verdict); reason != "" {
				row.MarkersReason = set.verdict.Reason
				row.Reasons = append(row.Reasons, reason)
			}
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

func sortRows(rows []Row, key string, desc bool) {
	less := func(a, b Row) int {
		switch key {
		case SortDuration:
			if c := cmp.Compare(a.DurationSec, b.DurationSec); c != 0 {
				return c
			}
		case SortFiles:
			if c := cmp.Compare(a.FileCount, b.FileCount); c != 0 {
				return c
			}
		}
		if c := cmp.Compare(strings.ToLower(a.Title), strings.ToLower(b.Title)); c != 0 {
			return c
		}
		return cmp.Compare(a.BookID, b.BookID)
	}
	slices.SortStableFunc(rows, func(a, b Row) int {
		if desc {
			return less(b, a)
		}
		return less(a, b)
	})
}
