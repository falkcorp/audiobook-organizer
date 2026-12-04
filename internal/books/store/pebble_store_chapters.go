// file: internal/books/store/pebble_store_chapters.go
// version: 1.0.1
// guid: 0f6522aa-ef55-433a-a7b2-73cc1c898134
// last-edited: 2026-11-09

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
// of the set carries the same value, and that value is either empty (a writer
// that records no provenance, the legacy shape) or a chaptersource.Valid
// source. chaptersource.Unknown is a read-time value and is refused on write.
func validateChapterSources(bookID string, chapters []Chapter) error {
	first := chapters[0].Source
	for i, c := range chapters {
		if c.Source != first {
			return fmt.Errorf("chapters:%s: chapter %d has source %q but chapter 0 has %q; a set has one source",
				bookID, i, c.Source, first)
		}
	}
	if first != "" && !chaptersource.Valid(first) {
		return fmt.Errorf("chapters:%s: %q is not a valid chapter source", bookID, first)
	}
	return nil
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
}

var _ ChapterSetScanner = (*PebbleStore)(nil)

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
	return nil
}
