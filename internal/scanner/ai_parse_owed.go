// file: internal/scanner/ai_parse_owed.go
// guid: 05dd75fa-3762-4087-b453-1c10bcafe1d6

package scanner

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// Books owed an AI filename parse.
//
// A scan asks the AI about a book once, when it creates the book
// (ProcessBooksParallel nominates only createdRowID books). A parse no endpoint
// answered is therefore never asked for again by a scan, so it is recorded here
// and books.library.ai-parse asks again on its schedule, or when started with
// no books.
//
// Being owed writes no scan-cache stamp: only an attempted parse earns one (see
// the stamp site in runAIBatchPhase).

// aiParseOwedKeyPrefix namespaces the records in the raw KV store, one per book
// row ID.
const aiParseOwedKeyPrefix = "scanner:ai_parse_owed:"

// maxAIParseOwedAttempts is how many runs may ask about an owed book, while the
// AI is answering for other books, before it is dropped. A run in which no
// batch succeeded is an outage and costs a book nothing.
const maxAIParseOwedAttempts = 10

// aiParseOwedPerRun is how many owed books one run asks about; the rest wait
// for the next one.
const aiParseOwedPerRun = 500

// aiParseOwed is one owed parse.
type aiParseOwed struct {
	Book     AIParseCandidate  `json:"book"`
	Since    time.Time         `json:"since"`
	LastAt   time.Time         `json:"last_at"`
	Attempts int               `json:"attempts,omitzero"`
	Had      aiParseFieldsHeld `json:"had"`
}

// aiParseFieldsHeld says which AI-fillable fields a book's row held when its
// parse was deferred. One that is empty by the time the parse runs was cleared
// by somebody, and a guess from a file name must not put it back.
type aiParseFieldsHeld struct {
	Title     bool `json:"title,omitzero"`
	Author    bool `json:"author,omitzero"`
	Series    bool `json:"series,omitzero"`
	Narrator  bool `json:"narrator,omitzero"`
	Publisher bool `json:"publisher,omitzero"`
	Year      bool `json:"year,omitzero"`
}

func aiParseFieldsOf(b *database.Book) aiParseFieldsHeld {
	return aiParseFieldsHeld{
		Title:     b.Title != "",
		Author:    !isBlankID(b.AuthorID),
		Series:    b.SeriesID != nil,
		Narrator:  !isBlankPtr(b.Narrator),
		Publisher: !isBlankPtr(b.Publisher),
		Year:      hasReleaseYear(b),
	}
}

// clearedSince reports whether a field h held is empty in now.
func (h aiParseFieldsHeld) clearedSince(now aiParseFieldsHeld) bool {
	return h.Title && !now.Title || h.Author && !now.Author || h.Series && !now.Series ||
		h.Narrator && !now.Narrator || h.Publisher && !now.Publisher || h.Year && !now.Year
}

func aiParseOwedKey(id string) string { return aiParseOwedKeyPrefix + id }

// aiParseTarget is the row an AI parse of book id would write: the book, or its
// group's primary. Nil when the book is gone or was put away, which owes
// nothing any more.
func aiParseTarget(store scannerStore, id string) (*database.Book, error) {
	row, err := store.GetBookByID(id)
	if err != nil || row == nil {
		return nil, err
	}
	primary, err := primaryVersionOf(store, row)
	if err != nil {
		return nil, err
	}
	if primary != nil {
		row = primary
	}
	if isPutAway(row) {
		return nil, nil
	}
	return row, nil
}

// settleAIParse brings the owed records in step with what a phase did: cands[i]
// is the book the phase saw as books[i]. A settled book's record goes; one the
// phase left unanswered gets a record, or one more attempt on the record it
// has. It fills s.BooksOwed and s.BooksDropped.
//
// A run somebody cancelled defers nothing: they stopped the work. A run cut off
// by a restart resumes from the start, and one past its time limit defers.
func settleAIParse(ctx context.Context, cands []AIParseCandidate, s *AIPhaseSummary, log logger.Logger) {
	store := getStore()
	if store == nil {
		return
	}
	cancelled := ctx.Err() != nil && !errors.Is(ctx.Err(), context.DeadlineExceeded)
	unanswered := make(map[int]bool, len(s.unanswered)) // index -> it was asked about
	for _, u := range s.unanswered {
		unanswered[u.index] = u.asked
	}
	for i, c := range cands {
		if c.ID == "" {
			continue
		}
		raw, err := store.GetRaw(aiParseOwedKey(c.ID))
		if err != nil {
			log.Warn("AI parse: could not read the owed record of book %s: %v", c.ID, err)
			continue
		}
		asked, open := unanswered[i]
		if !open {
			if len(raw) > 0 {
				if err := store.DeleteRaw(aiParseOwedKey(c.ID)); err != nil {
					log.Warn("AI parse: could not clear the owed record of book %s: %v", c.ID, err)
				}
			}
			continue
		}
		if cancelled {
			if len(raw) > 0 {
				s.BooksOwed++
			}
			continue
		}
		var owed aiParseOwed
		if len(raw) == 0 || json.Unmarshal(raw, &owed) != nil {
			row, terr := aiParseTarget(store, c.ID)
			if terr != nil {
				log.Warn("AI parse: could not read book %s to defer its parse: %v", c.ID, terr)
				continue
			}
			if row == nil {
				continue
			}
			owed = aiParseOwed{Book: c, Since: time.Now().UTC(), Had: aiParseFieldsOf(row)}
		}
		if asked && s.BatchesOK > 0 {
			owed.Attempts++
		}
		if owed.Attempts >= maxAIParseOwedAttempts {
			s.BooksDropped++
			log.Warn("AI parse: no longer asking about %s: %d runs got no usable answer", c.FilePath, owed.Attempts)
			if err := store.DeleteRaw(aiParseOwedKey(c.ID)); err != nil {
				log.Warn("AI parse: could not clear the owed record of book %s: %v", c.ID, err)
			}
			continue
		}
		owed.LastAt = time.Now().UTC()
		raw, err = json.Marshal(owed)
		if err == nil {
			err = store.SetRaw(aiParseOwedKey(c.ID), raw)
		}
		if err != nil {
			log.Warn("AI parse: could not record that book %s is owed a parse: %v", c.ID, err)
			continue
		}
		s.BooksOwed++
	}
}

// HasOwedAIParse reports whether any book is owed a parse.
func HasOwedAIParse() (bool, error) {
	store := getStore()
	if store == nil {
		return false, nil
	}
	pairs, _, err := store.ScanPrefixPage(aiParseOwedKeyPrefix, "", 1)
	return len(pairs) > 0, err
}

// loadOwedAIParse returns the books to ask about now, least-asked and
// longest-waiting first, and how many more are owed beyond limit. A record that
// is owed nothing any more is deleted: its book is gone or put away, has a
// title, author and series by now, or had a field cleared since.
func loadOwedAIParse(store scannerStore, limit int, log logger.Logger) ([]AIParseCandidate, int, error) {
	var all []aiParseOwed
	var stale []string
	for after := ""; ; {
		pairs, next, err := store.ScanPrefixPage(aiParseOwedKeyPrefix, after, 500)
		if err != nil {
			return nil, 0, fmt.Errorf("list owed AI parses: %w", err)
		}
		for _, p := range pairs {
			var o aiParseOwed
			if err := json.Unmarshal(p.Value, &o); err != nil || o.Book.ID == "" {
				log.Warn("AI parse: dropping an unreadable owed record %s: %v", p.Key, err)
				stale = append(stale, p.Key)
				continue
			}
			all = append(all, o)
		}
		if next == "" {
			break
		}
		after = next
	}
	slices.SortFunc(all, func(a, b aiParseOwed) int {
		return cmp.Or(cmp.Compare(a.Attempts, b.Attempts), a.Since.Compare(b.Since), cmp.Compare(a.Book.ID, b.Book.ID))
	})
	var out []AIParseCandidate
	left := 0
	for i, o := range all {
		if len(out) == limit {
			left = len(all) - i
			break
		}
		row, err := aiParseTarget(store, o.Book.ID)
		if err != nil {
			log.Warn("AI parse: could not read owed book %s, leaving it for the next run: %v", o.Book.ID, err)
			left++
			continue
		}
		if row != nil {
			now := aiParseFieldsOf(row)
			if !o.Had.clearedSince(now) && !(now.Title && now.Author && now.Series) {
				out = append(out, o.Book)
				continue
			}
		}
		stale = append(stale, aiParseOwedKey(o.Book.ID))
	}
	if len(stale) > 0 {
		if err := store.DeleteRawBatch(stale); err != nil {
			log.Warn("AI parse: could not clear %d owed record(s) that no longer apply: %v", len(stale), err)
		}
	}
	return out, left, nil
}
