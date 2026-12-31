// file: internal/readinghistory/readinghistory.go
// guid: 55cc739b-7a2e-40c3-9478-3cb3658be4b7

// Package readinghistory answers "what have I read, and when": one person's
// book states joined with the books they name, plus the books an imported list
// says they read elsewhere. The download route and the AI tools share it.
package readinghistory

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// Row sources.
const (
	SourceLibrary   = "library"
	SourceElsewhere = "elsewhere"
)

// Statuses are the statuses a caller may ask for.
var Statuses = []string{
	database.UserBookStatusFinished,
	database.UserBookStatusInProgress,
	database.UserBookStatusAbandoned,
	database.UserBookStatusUnstarted,
}

// ErrNoUser refuses a history for nobody: ListElsewhere reads an empty user id
// as "everyone".
var ErrNoUser = errors.New("reading history: a user is required")

// Store is what a history reads.
type Store interface {
	ListUserBookStatesByStatus(userID, status string, limit, offset int) ([]database.UserBookState, error)
	GetBooksByIDs(ids []string) ([]database.Book, error)
	GetAuthorsByIDs(ids []int) (map[int]*database.Author, error)
	GetAuthorsByBookIDs(ctx context.Context, bookIDs []string) (map[string][]database.Author, error)
	GetNarratorsByBookIDs(ctx context.Context, bookIDs []string) (map[string][]database.Narrator, error)
	GetSeriesByIDs(ids []int) (map[int]*database.Series, error)
}

// ElsewhereStore lists the books read outside the library.
type ElsewhereStore interface {
	ListElsewhere(userID string) ([]database.MasterListElsewhere, error)
}

// Filter narrows a history. The zero value is every finished book of the
// library.
type Filter struct {
	// Statuses defaults to finished.
	Statuses []string
	// FinishedFrom and FinishedTo bound the finish time: from inclusive, to
	// exclusive. Either one leaves out the rows with no finish date, which
	// Result.Undated counts.
	FinishedFrom, FinishedTo time.Time
	// Elsewhere adds the books an imported list says were read elsewhere.
	Elsewhere bool
}

// Row is one book of a history.
type Row struct {
	BookID          string     `json:"book_id,omitempty"`
	Title           string     `json:"title"`
	Authors         []string   `json:"authors,omitempty"`
	Series          string     `json:"series,omitempty"`
	SeriesNumber    *int       `json:"series_number,omitempty"`
	Narrators       []string   `json:"narrators,omitempty"`
	DurationSeconds *int       `json:"duration_seconds,omitempty"`
	ASIN            string     `json:"asin,omitempty"`
	ISBN            string     `json:"isbn,omitempty"`
	Status          string     `json:"status"`
	FinishedAt      *time.Time `json:"finished_at,omitempty"`
	LastActivityAt  *time.Time `json:"last_activity_at,omitempty"`
	ProgressPct     int        `json:"progress_pct"`
	Source          string     `json:"source"`
	// Rating is the person's own rating of the book.
	Rating   *database.UserRating `json:"rating,omitempty"`
	SeriesID *int                 `json:"-"`

	group string
}

// Result is a history and what it could not say.
type Result struct {
	Rows []Row `json:"rows"`
	// Undated counts the finished books with no finish date, before the date
	// bounds: a dated answer leaves them out.
	Undated int `json:"undated"`
	// MissingBooks counts states whose book is no longer in the library.
	MissingBooks int `json:"missing_books"`
	// Unreadable counts states and books that could not be read.
	Unreadable int `json:"unreadable"`
}

// bookChunk is how many books one worker reads at a time.
const bookChunk = 200

// maxMergeHops bounds a chain of merges.
const maxMergeHops = 8

// For returns userID's history. Books hidden from the person ctx belongs to
// are left out, and an unknown answer to "which are hidden" is an error, never
// the full list. elsewhere may be nil.
func For(ctx context.Context, store Store, elsewhere ElsewhereStore, userID string, f Filter) (*Result, error) {
	if userID == "" {
		return nil, ErrNoUser
	}
	hidden, err := audiobooks.HiddenFrom(ctx, store)
	if err != nil {
		return nil, fmt.Errorf("reading history: hidden books: %w", err)
	}
	statuses := f.Statuses
	if len(statuses) == 0 {
		statuses = []string{database.UserBookStatusFinished}
	}

	res := &Result{Rows: []Row{}}
	var states []database.UserBookState
	for _, st := range statuses {
		list, err := store.ListUserBookStatesByStatus(userID, st, 0, 0)
		n, partial := database.UnreadableMemberCount(err)
		if err != nil && !partial {
			return nil, fmt.Errorf("reading history: list %s: %w", st, err)
		}
		res.Unreadable += n
		states = append(states, list...)
	}

	books, bad, err := loadBooks(ctx, store, states)
	if err != nil {
		return nil, err
	}
	var kept []*database.Book
	seen := map[string]int{} // book id -> row
	for _, st := range states {
		if bad[st.BookID] {
			res.Unreadable++
			continue
		}
		b := survivor(books, st.BookID)
		if b == nil {
			res.MissingBooks++
			continue
		}
		if hidden.HasAny(st.BookID, b.ID) {
			continue
		}
		row := stateRow(b, st)
		if i, ok := seen[b.ID]; ok { // a merged copy and the book it became
			res.Rows[i] = better(res.Rows[i], row)
			continue
		}
		seen[b.ID] = len(res.Rows)
		res.Rows = append(res.Rows, row)
		kept = append(kept, b)
	}
	if err := credit(ctx, store, res.Rows, kept); err != nil {
		return nil, err
	}
	res.Rows = foldVersions(res.Rows)

	if f.Elsewhere && elsewhere != nil {
		recs, err := elsewhere.ListElsewhere(userID)
		if err != nil {
			return nil, fmt.Errorf("reading history: read elsewhere: %w", err)
		}
		for _, r := range recs {
			if slices.Contains(statuses, r.Status) {
				res.Rows = append(res.Rows, elsewhereRow(r))
			}
		}
	}

	bounded := !f.FinishedFrom.IsZero() || !f.FinishedTo.IsZero()
	res.Rows = slices.DeleteFunc(res.Rows, func(r Row) bool {
		if r.FinishedAt == nil {
			if r.Status == database.UserBookStatusFinished {
				res.Undated++
			}
			return bounded
		}
		return (!f.FinishedFrom.IsZero() && r.FinishedAt.Before(f.FinishedFrom)) ||
			(!f.FinishedTo.IsZero() && !r.FinishedAt.Before(f.FinishedTo))
	})
	slices.SortStableFunc(res.Rows, newestFirst)
	return res, nil
}

// loadBooks reads the states' books, and the books those were merged into. bad
// names the ones whose row could not be read.
func loadBooks(ctx context.Context, store Store, states []database.UserBookState) (map[string]*database.Book, map[string]bool, error) {
	books, bad := map[string]*database.Book{}, map[string]bool{}
	want := make([]string, 0, len(states))
	for _, st := range states {
		want = append(want, st.BookID)
	}
	for hop := 0; len(want) > 0 && hop < maxMergeHops; hop++ {
		slices.Sort(want)
		want = slices.Compact(want)
		chunks := slices.Collect(slices.Chunk(want, bookChunk))
		got, failed := make([][]database.Book, len(chunks)), make([][]string, len(chunks))
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(runtime.NumCPU())
		for i, ids := range chunks {
			g.Go(func() error {
				if err := gctx.Err(); err != nil {
					return err
				}
				rows, err := store.GetBooksByIDs(ids)
				if err != nil {
					// The read stops at the first bad row: read them one by
					// one, so one bad row costs one book.
					rows = rows[:0]
					for _, id := range ids {
						one, err := store.GetBooksByIDs([]string{id})
						if err != nil {
							failed[i] = append(failed[i], id)
							continue
						}
						rows = append(rows, one...)
					}
				}
				got[i] = rows
				return nil
			})
		}
		if err := g.Wait(); err != nil {
			return nil, nil, err
		}
		want = want[:0]
		for i := range got {
			for _, id := range failed[i] {
				bad[id] = true
			}
			for j := range got[i] {
				b := &got[i][j]
				books[b.ID] = b
				if to := mergedInto(b); to != "" && books[to] == nil {
					want = append(want, to)
				}
			}
		}
	}
	return books, bad, nil
}

func mergedInto(b *database.Book) string {
	if b.MergedIntoBookID == nil {
		return ""
	}
	return *b.MergedIntoBookID
}

// survivor follows merges from id to the book that is left. A chain that leads
// nowhere ends at the last book there is.
func survivor(books map[string]*database.Book, id string) *database.Book {
	b := books[id]
	for hop := 0; b != nil && hop < maxMergeHops; hop++ {
		next := books[mergedInto(b)]
		if next == nil {
			break
		}
		b = next
	}
	return b
}

func stateRow(b *database.Book, st database.UserBookState) Row {
	r := Row{
		BookID: b.ID, Title: b.Title, SeriesID: b.SeriesID, SeriesNumber: b.SeriesSequence, DurationSeconds: b.Duration,
		ASIN: deref(b.ASIN), ISBN: cmp.Or(deref(b.ISBN13), deref(b.ISBN10)),
		Status: st.Status, FinishedAt: st.FinishedAt, ProgressPct: st.ProgressPct, Source: SourceLibrary, Rating: st.Rating,
	}
	if !st.LastActivityAt.IsZero() {
		at := st.LastActivityAt
		r.LastActivityAt = &at
	}
	if g := deref(b.VersionGroupID); g != "" {
		r.group = g + "\x00" + strings.ToLower(strings.TrimSpace(b.Title))
	}
	return r
}

func elsewhereRow(r database.MasterListElsewhere) Row {
	row := Row{Title: r.Title, Authors: r.Authors, ASIN: r.ASIN, ISBN: cmp.Or(r.ISBN13, r.ISBN10),
		Status: r.Status, Source: SourceElsewhere}
	if at, err := time.Parse(time.RFC3339, r.FinishedAt); err == nil {
		row.FinishedAt = &at
	}
	if r.Status == database.UserBookStatusFinished {
		row.ProgressPct = 100
	}
	return row
}

// credit fills in the authors, narrators and series. rows[i] is books[i].
func credit(ctx context.Context, store Store, rows []Row, books []*database.Book) error {
	ids := make([]string, len(books))
	var authorIDs, seriesIDs []int
	for i, b := range books {
		ids[i] = b.ID
		if b.AuthorID != nil {
			authorIDs = append(authorIDs, *b.AuthorID)
		}
		if b.SeriesID != nil {
			seriesIDs = append(seriesIDs, *b.SeriesID)
		}
	}
	authors, err := store.GetAuthorsByBookIDs(ctx, ids)
	if err != nil {
		return fmt.Errorf("reading history: authors: %w", err)
	}
	narrators, err := store.GetNarratorsByBookIDs(ctx, ids)
	if err != nil {
		return fmt.Errorf("reading history: narrators: %w", err)
	}
	main, err := store.GetAuthorsByIDs(authorIDs)
	if err != nil {
		return fmt.Errorf("reading history: authors: %w", err)
	}
	series, err := store.GetSeriesByIDs(seriesIDs)
	if err != nil {
		return fmt.Errorf("reading history: series: %w", err)
	}
	for i, b := range books {
		r := &rows[i]
		for _, a := range authors[b.ID] {
			r.Authors = append(r.Authors, a.Name)
		}
		if len(r.Authors) == 0 && b.AuthorID != nil && main[*b.AuthorID] != nil {
			r.Authors = []string{main[*b.AuthorID].Name}
		}
		for _, n := range narrators[b.ID] {
			r.Narrators = append(r.Narrators, n.Name)
		}
		if n := deref(b.Narrator); len(r.Narrators) == 0 && n != "" {
			r.Narrators = []string{n}
		}
		if b.SeriesID != nil && series[*b.SeriesID] != nil {
			r.Series = series[*b.SeriesID].Name
		}
	}
	return nil
}

// foldVersions lists a book finished in two versions once. The versions must
// also share a title: some version groups mix different books, and dropping one
// of those would lose it.
func foldVersions(rows []Row) []Row {
	out, at := rows[:0], map[string]int{}
	for _, r := range rows {
		key := r.group + "\x00" + r.Status
		if i, ok := at[key]; ok && r.group != "" {
			out[i] = better(out[i], r)
			continue
		}
		at[key] = len(out)
		out = append(out, r)
	}
	return out
}

// better is the row to keep of two for one book: the finished one, then the one
// finished first, then the one listened to furthest.
func better(a, b Row) Row {
	r := betterRead(a, b)
	r.Rating = database.CombineRatings(a.Rating, b.Rating)
	return r
}

func betterRead(a, b Row) Row {
	fa, fb := a.Status == database.UserBookStatusFinished, b.Status == database.UserBookStatusFinished
	switch {
	case fa != fb:
		if fb {
			return keepCredits(b, a)
		}
		return a
	case (a.FinishedAt == nil) != (b.FinishedAt == nil):
		if a.FinishedAt == nil {
			return keepCredits(b, a)
		}
		return a
	case a.FinishedAt != nil && b.FinishedAt.Before(*a.FinishedAt):
		return keepCredits(b, a)
	case a.FinishedAt == nil && b.ProgressPct > a.ProgressPct:
		return keepCredits(b, a)
	}
	return a
}

// keepCredits is r with the names of old where r has none.
func keepCredits(r, old Row) Row {
	if len(r.Authors) == 0 {
		r.Authors = old.Authors
	}
	if len(r.Narrators) == 0 {
		r.Narrators = old.Narrators
	}
	return r
}

// newestFirst orders by finish date, then last activity; rows with neither
// come last, by title.
func newestFirst(a, b Row) int {
	if c := later(a.FinishedAt, b.FinishedAt); c != 0 {
		return c
	}
	if c := later(a.LastActivityAt, b.LastActivityAt); c != 0 {
		return c
	}
	return cmp.Compare(strings.ToLower(a.Title), strings.ToLower(b.Title))
}

func later(a, b *time.Time) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return 1
	case b == nil:
		return -1
	}
	return b.Compare(*a)
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
