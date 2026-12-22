// file: internal/publishermerge/publishermerge.go
// guid: 5cd8b6e4-62cf-43d0-b595-545522281496

// Package publishermerge finds publishers written several ways ("Tantor Audio" /
// "Tantor Media, Inc." / "Tantor") and folds them into one publisher record,
// journaled for undo. It backs the Publishers view of Review → Authors.
//
// The records live in the store (books/store/pebble_store_publishers.go): a
// merged record owns every spelling it took in, so a later import with an old
// spelling is stored under the merged name and the group does not come back.
package publishermerge

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"unicode"

	"golang.org/x/sync/errgroup"
	"golang.org/x/text/unicode/norm"

	"github.com/falkcorp/audiobook-organizer/internal/authormerge"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
	"github.com/falkcorp/audiobook-organizer/internal/util"
)

// Spelling is one way books write a publisher.
type Spelling struct {
	Text      string `json:"text"`
	BookCount int    `json:"book_count"`
}

// Publisher is one record in a group with the books that carry it.
type Publisher struct {
	ID        int    `json:"id"`
	Name      string `json:"name"`
	BookCount int    `json:"book_count"`
	// Written are the texts books carry for it, most used first. More than one,
	// or one that is not Name, means books still need respelling.
	Written []Spelling `json:"written"`
}

// Group is publishers that look like one. Canonical is the suggested keeper
// (most books). A group with no Variants is one publisher whose books spell it
// more than one way.
type Group struct {
	Canonical Publisher   `json:"canonical"`
	Variants  []Publisher `json:"variants"`
	BookCount int         `json:"book_count"`
	// Exact is true when the names differ only in case, spacing, punctuation,
	// "&" for "and", or a company ending (Inc, LLC, Ltd). Other groups share a
	// name once words like Audio, Media and Publishing are dropped, and need a
	// person to look: a publisher and its audio arm can be two companies.
	Exact bool `json:"exact"`
}

// companyEndings say what kind of company it is, never which one.
var companyEndings = map[string]bool{
	"inc": true, "incorporated": true, "llc": true, "ltd": true, "limited": true,
	"corp": true, "corporation": true, "co": true, "company": true, "gmbh": true, "plc": true,
}

// tradeWords are what publishers add to or drop from one name.
var tradeWords = map[string]bool{
	"audio": true, "audiobook": true, "audiobooks": true, "book": true, "books": true,
	"publishing": true, "publisher": true, "publishers": true, "publication": true, "publications": true,
	"media": true, "studio": true, "studios": true, "production": true, "productions": true,
	"press": true, "group": true, "entertainment": true, "digital": true,
}

// words folds a publisher name into its words: accents and case folded,
// apostrophes dropped, "&" read as "and", a leading "the" dropped.
func words(name string) []string {
	var b strings.Builder
	for _, r := range norm.NFD.String(name) {
		switch {
		case unicode.Is(unicode.Mn, r), r == '\'', r == '’':
		case r == '&':
			b.WriteString(" and ")
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(unicode.ToLower(r))
		default:
			b.WriteByte(' ')
		}
	}
	w := strings.Fields(b.String())
	if len(w) > 1 && w[0] == "the" {
		w = w[1:]
	}
	return w
}

func without(w []string, drop ...map[string]bool) string {
	var out []string
	for _, s := range w {
		if !slices.ContainsFunc(drop, func(m map[string]bool) bool { return m[s] }) {
			out = append(out, s)
		}
	}
	return strings.Join(out, "")
}

// keys returns a name's exact key (company endings dropped) and its loose key
// (trade words dropped too). A name made only of dropped words keeps them all.
func keys(name string) (exact, loose string) {
	w := words(name)
	if exact = without(w, companyEndings); exact == "" {
		exact = strings.Join(w, "")
	}
	if loose = without(w, companyEndings, tradeWords); loose == "" {
		loose = exact
	}
	return exact, loose
}

// FindDuplicates groups the publisher records, largest group first, and
// returns how many records there are.
func FindDuplicates(st database.PublisherReader) ([]Group, int, error) {
	records, err := st.ListPublishers()
	if err != nil {
		return nil, 0, err
	}
	refs, err := st.BookPublisherRefs()
	if err != nil {
		return nil, 0, err
	}
	return group(records, refs), len(records), nil
}

func group(records []database.Publisher, refs []database.BookPublisherRef) []Group {
	owner := map[string]int{}
	byID := make(map[int]*Publisher, len(records))
	for _, r := range records {
		byID[r.ID] = &Publisher{ID: r.ID, Name: r.Name}
		for _, f := range r.Folds() {
			owner[f] = r.ID
		}
	}
	written := map[int]map[string]int{}
	for _, r := range refs {
		if r.Trashed {
			continue
		}
		id, ok := owner[util.FoldKey(r.Publisher)]
		if !ok {
			continue
		}
		if written[id] == nil {
			written[id] = map[string]int{}
		}
		written[id][r.Publisher]++
		byID[id].BookCount++
	}
	byLoose := map[string][]Publisher{}
	for id, p := range byID {
		if p.BookCount == 0 {
			continue // nothing to fix, and a merge would only hide it
		}
		for text, n := range written[id] {
			p.Written = append(p.Written, Spelling{Text: text, BookCount: n})
		}
		sort.Slice(p.Written, func(i, j int) bool {
			if p.Written[i].BookCount != p.Written[j].BookCount {
				return p.Written[i].BookCount > p.Written[j].BookCount
			}
			return p.Written[i].Text < p.Written[j].Text
		})
		_, loose := keys(p.Name)
		byLoose[loose] = append(byLoose[loose], *p)
	}
	groups := []Group{}
	for _, ps := range byLoose {
		sort.Slice(ps, func(i, j int) bool {
			if ps[i].BookCount != ps[j].BookCount {
				return ps[i].BookCount > ps[j].BookCount
			}
			return ps[i].ID < ps[j].ID
		})
		if len(ps) == 1 && len(ps[0].Written) == 1 && ps[0].Written[0].Text == ps[0].Name {
			continue
		}
		g := Group{Canonical: ps[0], Variants: append([]Publisher{}, ps[1:]...), Exact: true}
		first, _ := keys(ps[0].Name)
		for _, p := range ps {
			g.BookCount += p.BookCount
			if k, _ := keys(p.Name); k != first {
				g.Exact = false
			}
		}
		groups = append(groups, g)
	}
	sort.Slice(groups, func(i, j int) bool {
		if groups[i].BookCount != groups[j].BookCount {
			return groups[i].BookCount > groups[j].BookCount
		}
		return groups[i].Canonical.ID < groups[j].Canonical.ID
	})
	return groups
}

// Store is what Merge reads and writes.
type Store interface {
	database.PublisherReader
	database.PublisherMerger
	authormerge.JournalStore
	ModifyBook(id string, fn func(*database.Book) error) (*database.Book, error)
}

// Options are the merge's hooks.
type Options struct {
	// LockBook holds one book against concurrent writers while it is
	// respelled. Nil takes no lock (tests).
	LockBook func(ctx context.Context, bookID string) (release func(), err error)
	// Progress is told how many books are done.
	Progress func(done, total int, msg string)
	// Workers bounds the books written at once (default 4).
	Workers int
}

// Result is what a merge did.
type Result struct {
	KeepID       int      `json:"keep_id"`
	Name         string   `json:"name"`
	Merged       int      `json:"merged"`
	Books        int      `json:"books"`
	BooksUpdated int      `json:"books_updated"`
	Failures     []string `json:"failures,omitempty"`
}

// Merge folds the mergeIDs records into keepID, names the result name (when not
// empty) and writes that name on every book, trashed ones included, whose
// publisher the record now owns under another spelling.
//
// The records are merged first, in one commit: from then on an import with an
// old spelling already lands under the merged name, so no new straggler appears
// while the books are rewritten. That order also makes a run started again
// after a restart finish the job: the merged-away records are gone, and the
// books left are found by the spellings the kept record owns.
func Merge(ctx context.Context, st Store, opID string, keepID int, mergeIDs []int, name string, opts Options) (Result, error) {
	res := Result{KeepID: keepID}
	plan, err := st.PlanPublisherMerge(keepID, mergeIDs, name)
	if err != nil {
		return res, err
	}
	res.Name = plan.After.Name
	if plan.Changes() {
		row, err := undo.NewPublisherMergeRecordsRow(plan)
		if err != nil {
			return res, err
		}
		void, err := authormerge.Step(st, opID, row)
		if err != nil {
			return res, fmt.Errorf("journal the publisher merge: %w", err)
		}
		if err := st.ApplyPublisherMerge(plan); err != nil {
			_ = void()
			return res, err
		}
		res.Merged = len(plan.Before) - 1
	}

	refs, err := st.BookPublisherRefs()
	if err != nil {
		return res, err
	}
	folds := map[string]bool{}
	for _, f := range plan.After.Folds() {
		folds[f] = true
	}
	var ids []string
	for _, r := range refs {
		if r.Publisher != res.Name && folds[util.FoldKey(r.Publisher)] {
			ids = append(ids, r.BookID)
		}
	}
	res.Books = len(ids)
	workers := opts.Workers
	if workers <= 0 {
		workers = 4
	}
	report := func(done int) {
		if opts.Progress != nil {
			opts.Progress(done, len(ids), fmt.Sprintf("Wrote %s on %d of %d book(s)", res.Name, done, len(ids)))
		}
	}
	report(0)
	var mu sync.Mutex
	done := 0
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(workers)
	// Each book id is listed once, so no two workers write the same book.
	for _, id := range ids {
		if gctx.Err() != nil {
			break
		}
		g.Go(func() error {
			wrote, err := respell(gctx, st, opID, id, res.Name, folds, opts.LockBook)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				res.Failures = append(res.Failures, fmt.Sprintf("book %s: %v", id, err))
			} else if wrote {
				res.BooksUpdated++
			}
			if done++; done%50 == 0 || done == len(ids) {
				report(done)
			}
			return nil
		})
	}
	_ = g.Wait()
	sort.Strings(res.Failures)
	return res, ctx.Err()
}

// respell writes name on one book that still carries a spelling in folds. It
// reports whether it wrote.
func respell(ctx context.Context, st Store, opID, bookID, name string, folds map[string]bool,
	lock func(context.Context, string) (func(), error)) (bool, error) {
	if lock != nil {
		release, err := lock(ctx, bookID)
		if err != nil {
			return false, fmt.Errorf("lock: %w", err)
		}
		defer release()
	}
	var void func() error
	wrote := false
	_, err := st.ModifyBook(bookID, func(b *database.Book) error {
		if b.Publisher == nil || *b.Publisher == name || !folds[util.FoldKey(*b.Publisher)] {
			return database.ErrSkipBookWrite
		}
		v, err := authormerge.Step(st, opID, undo.NewPublisherMergeBookRow(bookID, *b.Publisher, name))
		if err != nil {
			return fmt.Errorf("journal: %w", err)
		}
		void = v
		b.Publisher = new(name)
		wrote = true
		return nil
	})
	if err != nil {
		if void != nil {
			_ = void()
		}
		return false, err
	}
	return wrote, nil
}
