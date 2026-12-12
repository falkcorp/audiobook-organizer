// file: internal/books/store/pebble_store_chapters.go
// version: 1.0.2
// guid: 0f6522aa-ef55-433a-a7b2-73cc1c898134
// last-edited: 2026-12-12

package store

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/cockroachdb/pebble/v2"
	"github.com/falkcorp/audiobook-organizer/internal/chaptersource"
)

// Chapter is a single navigable chapter in a book's playback timeline,
// persisted per-book in Pebble. Mirrors the four fields a real
// Audiobookshelf 2.36.0 server requires verbatim
// (docs/specs/2026-07-29-abs-sync-api-design.md §1.8.5 item 7): chapters[]
// needs id:Int, start, end, title, with id being an Int index while every
// other ABS id is a String. ID 0 is a valid first chapter, so it is a plain
// int, never a pointer/omitempty.
type Chapter struct {
	ID       int     `json:"id"`
	StartSec float64 `json:"start_sec"`
	EndSec   float64 `json:"end_sec"`
	Title    string  `json:"title"`

	// Source records where this chapter set came from: one of the
	// internal/chaptersource values (embedded, provider:<name>, detected,
	// synthesized). It is a property of the whole set, kept on each chapter so
	// it travels with the rows it describes and an older binary, which ignores
	// unknown JSON fields, still reads the set. Empty means the row was stored
	// before provenance existed (or by a writer that does not say) and reads as
	// chaptersource.Unknown; nothing backfills it. Every chapter of a set
	// carries the same value, which SaveChaptersForBook enforces.
	//
	// Deliberately NOT mirrored onto audioutil.Chapter: that type is what the
	// ABS item response serializes, and AudioBooth and Lissen parse exactly
	// id/start/end/title.
	Source string `json:"source,omitempty"`
}

// ChapterSetSource returns the source a stored chapter set reads as. A set
// whose chapters disagree (never written by SaveChaptersForBook, but possible
// in a hand-edited row) reads as Unknown rather than as its first chapter.
func ChapterSetSource(chapters []Chapter) string {
	if len(chapters) == 0 {
		return chaptersource.Unknown
	}
	first := chapters[0].Source
	for _, c := range chapters[1:] {
		if c.Source != first {
			return chaptersource.Unknown
		}
	}
	return chaptersource.Effective(first)
}

// validateChapterSources enforces the write-side rule for Source: every chapter
// of the set carries the same value, and that value is a chaptersource.Valid
// source or chaptersource.Unknown. The empty string is refused: every writer
// names where its chapters came from, so an empty Source is a writer that forgot.
//
// Unknown is writable for exactly one reason: a verbatim copy of a set whose
// origin was never recorded (the iTunes clone copies a source book's chapter
// table to the clone). Such a copy must stay "unknown", not be refused and not be
// relabelled with a guess. Use LegacyChapterCopy to turn a read-back set into one.
func validateChapterSources(bookID string, chapters []Chapter) error {
	first := chapters[0].Source
	for i, c := range chapters {
		if c.Source != first {
			return fmt.Errorf("chapters:%s: chapter %d has source %q but chapter 0 has %q; a set has one source",
				bookID, i, c.Source, first)
		}
	}
	if first == "" {
		return fmt.Errorf("chapters:%s: a chapter set must name its source (chaptersource.Embedded, Provider(name), Detected, Synthesized, or Unknown for a verbatim copy of a legacy set)", bookID)
	}
	if first != chaptersource.Unknown && !chaptersource.Valid(first) {
		return fmt.Errorf("chapters:%s: %q is not a valid chapter source", bookID, first)
	}
	return nil
}

// LegacyChapterCopy returns chapters ready to be written to another book as a
// verbatim copy: a set that was stored before provenance existed (empty Source)
// is stamped chaptersource.Unknown, which SaveChaptersForBook accepts; a set that
// already has a source keeps it. The input is not modified.
func LegacyChapterCopy(chapters []Chapter) []Chapter {
	out := make([]Chapter, len(chapters))
	copy(out, chapters)
	for i := range out {
		if out[i].Source == "" {
			out[i].Source = chaptersource.Unknown
		}
	}
	return out
}

// chaptersKeyPrefix is the prefix every per-book chapters key shares.
const chaptersKeyPrefix = "chapters:"

func chaptersKey(bookID string) []byte {
	return []byte(chaptersKeyPrefix + bookID)
}

// GetChaptersForBook reads the ordered chapter list for bookID, or returns
// (nil, nil) when no chapters have ever been saved for it. Order is exactly
// as written by SaveChaptersForBook -- this method never re-sorts.
func (p *PebbleStore) GetChaptersForBook(bookID string) ([]Chapter, error) {
	val, closer, err := p.db.Get(chaptersKey(bookID))
	if err != nil {
		if errors.Is(err, pebble.ErrNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("pebble get chapters:%s: %w", bookID, err)
	}
	defer closer.Close()

	var chapters []Chapter
	if err := json.Unmarshal(val, &chapters); err != nil {
		return nil, fmt.Errorf("decode chapters:%s: %w", bookID, err)
	}
	return chapters, nil
}

// SaveChaptersForBook writes (or replaces) the ordered chapter list for
// bookID. The caller controls order; this method never re-sorts. Saving a
// nil or empty slice is equivalent to deleting the entry -- it does not
// store an empty JSON array blob, so a subsequent GetChaptersForBook returns
// (nil, nil) rather than ([]Chapter{}, nil).
func (p *PebbleStore) SaveChaptersForBook(bookID string, chapters []Chapter) error {
	if len(chapters) == 0 {
		return p.DeleteChaptersForBook(bookID)
	}
	if err := validateChapterSources(bookID, chapters); err != nil {
		return err
	}
	data, err := json.Marshal(chapters)
	if err != nil {
		return fmt.Errorf("encode chapters:%s: %w", bookID, err)
	}
	if err := p.db.Set(chaptersKey(bookID), data, pebble.Sync); err != nil {
		return fmt.Errorf("pebble set chapters:%s: %w", bookID, err)
	}
	p.chapterGen.Add(1)
	return nil
}

// ChapterSetScanner walks every stored chapter set in key order. It is a
// capability, resolved with AsCapability (store_capability.go), not part of
// ChapterReader or Store: the one caller is the chapter review queue, which needs
// the whole table in a single pass instead of one point read per book.
type ChapterSetScanner interface {
	// ScanChapterSets calls fn once per stored set with the book ID and the
	// decoded chapters, in book-ID order. fn must not retain the slice. A
	// non-nil error from fn stops the walk and is returned. A row that does not
	// decode is an error naming its key, not a skipped row: a queue built over a
	// table it could not fully read would under-report.
	ScanChapterSets(fn func(bookID string, chapters []Chapter) error) error
	// ChapterGeneration is a counter that moves on every write to the two stores
	// the chapter review queue reads: the chapter table (SaveChaptersForBook and
	// DeleteChaptersForBook; a DeleteBook moves ListingGeneration instead) and the
	// chapters.refused review items (every upsert that wrote, decision, claim and
	// delete, and a RebuildReviewStatusIndex that wrote). Read it BEFORE a scan: a
	// result built from a scan is then current as of that generation or newer,
	// never older, so a cache keyed on it can only be too eager to rebuild, not
	// stale. It counts this process's writes only (another process on the same
	// engine is invisible to it), and not book, book-file or version rows: those
	// move ListingGeneration, which a cache of the queue compares as well.
	ChapterGeneration() uint64
	// ListingGeneration is ChapterGeneration for the rest of what the queue lists
	// from (not the older LibraryGeneration, which deliberately ignores book-file
	// writes). It moves only for a write that changes a field the queue reads: a
	// book written with a different title, author_id or soft-delete flag, a book
	// created or deleted; a book file created, deleted, or written with a different
	// book_id, version_id, retired flag, duration, title, path or original
	// filename; an author created, deleted or renamed; a version write that
	// changes which version of a book is active. It does NOT move for the writes a
	// library scan makes on every file (scan-cache stamps, fingerprints, hashes),
	// nor for credits, series, narrators, works, import paths, aliases or blocked
	// hashes. Where a write cannot be compared with the row it replaces it moves.
	// The field list is in listing_fields.go. Read both counters BEFORE a scan and
	// compare both: a result is current only when neither has moved past what it
	// was built from. It counts this process's writes only.
	ListingGeneration() uint64
	// ActiveVersionIDs returns each book's active version ID, for the books that
	// have one (the idx:bv:active: index): one prefix scan, so a derivation over
	// the whole library need not ask per book. A book absent from the map has no
	// active version.
	ActiveVersionIDs() (map[string]string, error)
}

var _ ChapterSetScanner = (*PebbleStore)(nil)

// ChapterGeneration implements ChapterSetScanner.
func (p *PebbleStore) ChapterGeneration() uint64 { return p.chapterGen.Load() }

// ListingGeneration implements ChapterSetScanner. It is bumped by the memdb
// write-through helpers that replace a book, book-file or author row
// (memSyncListing in memdb_sync.go, when a listed field differs) and by the book
// version writers when the active version changes (pebble_store.go).
func (p *PebbleStore) ListingGeneration() uint64 { return p.listingGen.Load() }

// ActiveVersionIDs implements ChapterSetScanner with one prefix iterator.
func (p *PebbleStore) ActiveVersionIDs() (map[string]string, error) {
	prefix := []byte("idx:bv:active:")
	iter, err := p.db.NewIter(&pebble.IterOptions{LowerBound: prefix, UpperBound: prefixEnd(prefix)})
	if err != nil {
		return nil, fmt.Errorf("pebble scan active versions: %w", err)
	}
	defer iter.Close()
	out := map[string]string{}
	for ok := iter.First(); ok; ok = iter.Next() {
		out[string(iter.Key()[len(prefix):])] = string(iter.Value())
	}
	if err := iter.Error(); err != nil {
		return nil, fmt.Errorf("pebble scan active versions: %w", err)
	}
	return out, nil
}

// ScanChapterSets implements ChapterSetScanner with one prefix iterator.
func (p *PebbleStore) ScanChapterSets(fn func(bookID string, chapters []Chapter) error) error {
	prefix := []byte(chaptersKeyPrefix)
	iter, err := p.db.NewIter(&pebble.IterOptions{LowerBound: prefix, UpperBound: prefixEnd(prefix)})
	if err != nil {
		return fmt.Errorf("pebble scan chapters: %w", err)
	}
	defer iter.Close()
	for ok := iter.First(); ok; ok = iter.Next() {
		bookID := string(iter.Key()[len(prefix):])
		var chapters []Chapter
		if err := json.Unmarshal(iter.Value(), &chapters); err != nil {
			return fmt.Errorf("decode chapters:%s: %w", bookID, err)
		}
		if err := fn(bookID, chapters); err != nil {
			return err
		}
	}
	return iter.Error()
}

// DeleteChaptersForBook removes the chapter list for bookID. Missing keys
// are not an error (mirrors DeleteMetadataCache).
func (p *PebbleStore) DeleteChaptersForBook(bookID string) error {
	if err := p.db.Delete(chaptersKey(bookID), pebble.Sync); err != nil {
		return fmt.Errorf("pebble delete chapters:%s: %w", bookID, err)
	}
	p.chapterGen.Add(1)
	return nil
}
