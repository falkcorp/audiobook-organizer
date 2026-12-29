// file: internal/narratormerge/narratormerge.go
// guid: 7bece18c-e9a6-4df3-b94f-856622ec2434

// Package narratormerge finds narrator records that are one person under two
// spellings ("R.C. Bray" / "R. C. Bray", NFC vs NFD "Ramón") and folds them into
// one, journaled for undo. It backs the Narrators view of Review → Authors
// (owner ask 2026-12-21: "Where's my page to start dealing with author and
// narrator dupes?"). Authors have had this for a long time; narrators had no
// duplicate finder, no merge and no undo at all.
package narratormerge

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"

	"golang.org/x/sync/errgroup"

	"github.com/falkcorp/audiobook-organizer/internal/authormerge"
	"github.com/falkcorp/audiobook-organizer/internal/authorname"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/personname"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
	"github.com/falkcorp/audiobook-organizer/internal/util"
)

// Narrator is one record in a group, with the books that credit it.
type Narrator struct {
	ID        int    `json:"id"`
	Name      string `json:"name"`
	BookCount int    `json:"book_count"`
}

// Group is narrators that look like one person. Canonical is the suggested
// keeper (most books); Variants are the rest.
type Group struct {
	Canonical Narrator   `json:"canonical"`
	Variants  []Narrator `json:"variants"`
	BookCount int        `json:"book_count"`
	// Exact is true when every member folds to the same key (same letters,
	// only case, accents, spacing or punctuation differ). Other groups were
	// paired by the looser rules in match.go (word order, a middle initial, one
	// typing slip) and need a person to look before merging; the page's "Merge
	// all" covers exact groups only.
	Exact bool `json:"exact"`
}

// placeholderNames are narrator values that mean "no narrator known", folded.
// They are never grouped: "narrator" and "No narrator" are not one person.
var placeholderNames = map[string]bool{
	"narrator": true, "nonarrator": true, "narratorunknown": true,
	"unknownnarrator": true, "none": true, "na": true,
}

// IsPlaceholder reports whether a narrator name is a stand-in, not a person.
func IsPlaceholder(name string) bool {
	return authorname.IsPlaceholderAuthor(name) || placeholderNames[util.FoldKey(name)] || personname.IsNoAnswer(name)
}

// ReadStore is what FindDuplicates reads.
type ReadStore interface {
	ListNarrators() ([]database.Narrator, error)
	BookNarratorsLinking(narratorIDs map[int]bool) (map[string][]database.BookNarrator, error)
}

// BookCounts counts, per narrator id, the books whose book_narrators list names
// it (one pass over the junction, every book state included, like the delete
// guard's count).
func BookCounts(st ReadStore, narrators []database.Narrator) (map[int]int, error) {
	ids := make(map[int]bool, len(narrators))
	for _, n := range narrators {
		ids[n.ID] = true
	}
	links, err := st.BookNarratorsLinking(ids)
	if err != nil {
		return nil, err
	}
	counts := make(map[int]int, len(narrators))
	for _, rows := range links {
		seen := map[int]bool{}
		for _, r := range rows {
			if !seen[r.NarratorID] {
				seen[r.NarratorID] = true
				counts[r.NarratorID]++
			}
		}
	}
	return counts, nil
}

// FindDuplicates groups the store's narrators by the rules in match.go: the
// same letters (case, accents, spacing and punctuation folded, "Last, First"
// read in order), or names that agree in every part but a middle initial or one
// typing slip. Groups are ordered by book count, largest first.
func FindDuplicates(st ReadStore) ([]Group, int, error) {
	narrators, err := st.ListNarrators()
	if err != nil {
		return nil, 0, err
	}
	counts, err := BookCounts(st, narrators)
	if err != nil {
		return nil, 0, err
	}
	return Group0(narrators, counts), len(narrators), nil
}

// Group0 is FindDuplicates over given rows and counts (the pure part).
func Group0(narrators []database.Narrator, counts map[int]int) []Group {
	people := make([]database.Narrator, 0, len(narrators))
	names := make([]string, 0, len(narrators))
	for _, n := range narrators {
		if !IsPlaceholder(n.Name) {
			people = append(people, n)
			names = append(names, n.Name)
		}
	}
	var members [][]Narrator
	for _, idx := range clusterSimilar(names) {
		ms := make([]Narrator, 0, len(idx))
		for _, i := range idx {
			ms = append(ms, Narrator{ID: people[i].ID, Name: people[i].Name, BookCount: counts[people[i].ID]})
		}
		members = append(members, ms)
	}
	var groups []Group
	for _, ms := range members {
		if len(ms) < 2 {
			continue
		}
		sort.Slice(ms, func(i, j int) bool {
			if ms[i].BookCount != ms[j].BookCount {
				return ms[i].BookCount > ms[j].BookCount
			}
			return ms[i].ID < ms[j].ID
		})
		total := 0
		for _, m := range ms {
			total += m.BookCount
		}
		exact := true
		key := util.FoldKey(ms[0].Name)
		for _, m := range ms[1:] {
			if util.FoldKey(m.Name) != key {
				exact = false
				break
			}
		}
		groups = append(groups, Group{Canonical: ms[0], Variants: ms[1:], BookCount: total, Exact: exact})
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
	ReadStore
	authormerge.JournalStore
	narratorRows
	bookCredits
}

// narratorRows are the merged narrators' own rows.
type narratorRows interface {
	GetNarratorByID(id int) (*database.Narrator, error)
	CountNarratorBookLinks(narratorID int) (int, error)
	DeleteNarrator(id int) error
}

// bookCredits are the books that name a merged narrator.
type bookCredits interface {
	GetBookByID(id string) (*database.Book, error)
	ModifyBookNarrators(bookID string, fn func([]database.BookNarrator) ([]database.BookNarrator, error)) ([]database.BookNarrator, error)
	BookIDsWithNarratorText(match func(text string) bool) ([]string, error)
	ModifyBookCredits(bookID string, fn func(book *database.Book, credits *database.BookCreditsEdit) error) (*database.Book, database.BookCreditsEdit, error)
}

// Options are the merge's hooks.
type Options struct {
	// LockBook holds one book against concurrent writers (the scan, other
	// jobs) while its credits are rewritten. Nil takes no lock (tests).
	LockBook func(ctx context.Context, bookID string) (release func(), err error)
	// Progress is told how many of the merged-away narrators are done.
	Progress func(done, total int, msg string)
	// Workers bounds the books rewritten at once for one narrator (default 4).
	Workers int
}

// Result is what a merge did.
type Result struct {
	KeepID       int    `json:"keep_id"`
	KeepName     string `json:"keep_name"`
	Requested    int    `json:"requested"`
	Merged       int    `json:"merged"`
	AlreadyGone  int    `json:"already_gone"`
	BooksUpdated int    `json:"books_updated"`
	// TextOnlyUpdated is the part of BooksUpdated that credited no merged-away
	// narrator but spelled the name the old way in their narrator text.
	TextOnlyUpdated int `json:"text_only_updated"`
	// OrphansCleared counts credits dropped because their book no longer exists.
	OrphansCleared int      `json:"orphans_cleared"`
	MergedIDs      []int    `json:"merged_ids,omitempty"`
	Failures       []string `json:"failures,omitempty"`
}

// Merge folds mergeIDs into keepID: every book that credits a merged-away
// narrator gets the kept one instead (list and narrator text, one commit per
// book, journaled first as a narrator_merge_credits row), then the merged-away
// narrator, once no book credits it, is journaled (narrator_merge_delete) and
// deleted. A credit left behind by a book that no longer exists is cleared
// (record-only in the ledger: there is no book to put it back on), since it
// would otherwise hold the narrator undeletable for good. Last, books that only
// spell the name the old way in their narrator text are respelled; that pass
// runs even when every merged id is already gone, so repeating a merge finishes
// the text of an earlier one.
//
// Narrators are done one after another; one narrator's books are rewritten by a
// bounded pool, each book by exactly one worker. A book or narrator that fails
// is named in Failures and the rest go on; the error return is for a merge that
// could not start.
func Merge(ctx context.Context, st Store, opID string, keepID int, mergeIDs []int, opts Options) (Result, error) {
	res := Result{KeepID: keepID}
	keep, err := st.GetNarratorByID(keepID)
	if err != nil {
		return res, fmt.Errorf("read narrator %d: %w", keepID, err)
	}
	if keep == nil {
		return res, fmt.Errorf("narrator %d to keep does not exist", keepID)
	}
	res.KeepName = keep.Name
	ids := make([]int, 0, len(mergeIDs))
	for _, id := range mergeIDs {
		if id != keepID && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	res.Requested = len(ids)
	workers := opts.Workers
	if workers <= 0 {
		workers = 4
	}
	losers := make([]database.Narrator, 0, len(ids))
	for i, id := range ids {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		if opts.Progress != nil {
			opts.Progress(i, len(ids), fmt.Sprintf("Merging narrator %d of %d into %s", i+1, len(ids), keep.Name))
		}
		loser, err := st.GetNarratorByID(id)
		if err != nil {
			res.Failures = append(res.Failures, fmt.Sprintf("narrator %d: %v", id, err))
			continue
		}
		if loser == nil {
			res.AlreadyGone++
			continue
		}
		losers = append(losers, *loser)
		links, err := st.BookNarratorsLinking(map[int]bool{id: true})
		if err != nil {
			res.Failures = append(res.Failures, fmt.Sprintf("%s: find its books: %v", loser.Name, err))
			continue
		}
		bookIDs := make([]string, 0, len(links))
		for b := range links {
			bookIDs = append(bookIDs, b)
		}
		sort.Strings(bookIDs)

		var mu sync.Mutex
		var g errgroup.Group
		g.SetLimit(workers)
		// Each book id is handed to exactly one worker, so no two workers
		// ever write the same book.
		for _, bookID := range bookIDs {
			g.Go(func() error {
				got, berr := mergeBook(ctx, st, opID, bookID, *loser, *keep, opts.LockBook)
				mu.Lock()
				defer mu.Unlock()
				switch {
				case berr != nil:
					res.Failures = append(res.Failures, fmt.Sprintf("%s on book %s: %v", loser.Name, bookID, berr))
				case got == bookWritten:
					res.BooksUpdated++
				case got == orphanCleared:
					res.OrphansCleared++
				}
				return nil
			})
		}
		_ = g.Wait()

		left, err := st.CountNarratorBookLinks(id)
		if err != nil {
			res.Failures = append(res.Failures, fmt.Sprintf("%s: recount its books: %v", loser.Name, err))
			continue
		}
		if left > 0 {
			res.Failures = append(res.Failures, fmt.Sprintf("%s: still credited on %d book(s), not deleted", loser.Name, left))
			continue
		}
		row, err := undo.NewNarratorMergeDeleteRow(*loser, keepID)
		if err != nil {
			res.Failures = append(res.Failures, fmt.Sprintf("%s: %v", loser.Name, err))
			continue
		}
		void, err := authormerge.Step(st, opID, row)
		if err != nil {
			res.Failures = append(res.Failures, fmt.Sprintf("%s: journal the delete: %v", loser.Name, err))
			continue
		}
		if err := st.DeleteNarrator(id); err != nil {
			_ = void()
			res.Failures = append(res.Failures, fmt.Sprintf("%s: delete: %v", loser.Name, err))
			continue
		}
		res.Merged++
		res.MergedIDs = append(res.MergedIDs, id)
	}
	if err := ctx.Err(); err != nil {
		return res, err
	}
	respellTexts(ctx, st, opID, losers, *keep, workers, opts, &res)
	if opts.Progress != nil {
		opts.Progress(len(ids), len(ids), fmt.Sprintf("Merged %d narrator(s) into %s; %d book(s) updated", res.Merged, keep.Name, res.BooksUpdated))
	}
	return res, nil
}

// respellTexts respells the narrator text of books the credit pass did not
// reach: a write links a name to a record of any spelling (the store's fold
// lookup) and keeps the text as it came, so a book can credit the keeper, or
// nobody, and still show the old spelling. The credits list is left alone.
func respellTexts(ctx context.Context, st Store, opID string, losers []database.Narrator, keep database.Narrator,
	workers int, opts Options, res *Result) {
	names := []string{keep.Name}
	for _, l := range losers {
		names = append(names, l.Name)
	}
	respell := func(text string) string {
		for _, name := range names {
			if spellsDifferently(text, name, keep.Name) {
				text = ReplaceNarratorText(text, name, keep.Name)
			}
		}
		return text
	}
	bookIDs, err := st.BookIDsWithNarratorText(func(text string) bool { return respell(text) != text })
	if err != nil {
		res.Failures = append(res.Failures, fmt.Sprintf("find books that spell %s another way: %v", keep.Name, err))
		return
	}
	var mu sync.Mutex
	var g errgroup.Group
	g.SetLimit(workers)
	// As above, each book id goes to exactly one worker.
	for _, bookID := range bookIDs {
		g.Go(func() error {
			wrote, berr := rewriteBook(ctx, st, opID, bookID, opts.LockBook,
				func(rows []database.BookNarrator, text string) ([]database.BookNarrator, string) {
					return rows, respell(text)
				})
			mu.Lock()
			defer mu.Unlock()
			if berr != nil {
				res.Failures = append(res.Failures, fmt.Sprintf("narrator text of book %s: %v", bookID, berr))
			} else if wrote {
				res.BooksUpdated++
				res.TextOnlyUpdated++
			}
			return nil
		})
	}
	_ = g.Wait()
}

// bookOutcome is what mergeBook did to one book id.
type bookOutcome int

const (
	bookUnchanged bookOutcome = iota
	bookWritten
	orphanCleared
)

// mergeBook replaces loser with keep on one book, or drops the loser's credit
// when the book no longer exists.
func mergeBook(ctx context.Context, st Store, opID, bookID string, loser, keep database.Narrator,
	lock func(context.Context, string) (func(), error)) (bookOutcome, error) {
	b, err := st.GetBookByID(bookID)
	if err != nil {
		return bookUnchanged, fmt.Errorf("read book: %w", err)
	}
	if b == nil {
		return clearOrphan(ctx, st, opID, bookID, loser.ID, lock)
	}
	wrote, err := rewriteBook(ctx, st, opID, bookID, lock,
		func(rows []database.BookNarrator, text string) ([]database.BookNarrator, string) {
			return ReplaceNarrator(rows, loser.ID, keep.ID), ReplaceNarratorText(text, loser.Name, keep.Name)
		})
	if err != nil || !wrote {
		return bookUnchanged, err
	}
	return bookWritten, nil
}

// clearOrphan drops loserID from the narrator list of a book that no longer
// exists. The book is looked up again under its lock, so an id that came back
// meanwhile keeps its credit (and the merge reports the narrator as still
// credited).
func clearOrphan(ctx context.Context, st Store, opID, bookID string, loserID int,
	lock func(context.Context, string) (func(), error)) (bookOutcome, error) {
	if lock != nil {
		release, err := lock(ctx, bookID)
		if err != nil {
			return bookUnchanged, fmt.Errorf("lock: %w", err)
		}
		defer release()
	}
	if b, err := st.GetBookByID(bookID); err != nil {
		return bookUnchanged, fmt.Errorf("read book: %w", err)
	} else if b != nil {
		return bookUnchanged, nil
	}
	var void func() error
	_, err := st.ModifyBookNarrators(bookID, func(rows []database.BookNarrator) ([]database.BookNarrator, error) {
		left := slices.DeleteFunc(slices.Clone(rows), func(r database.BookNarrator) bool { return r.NarratorID == loserID })
		if len(left) == len(rows) {
			return nil, database.ErrSkipBookNarratorsWrite
		}
		row, err := undo.NewNarratorOrphanUnlinkRow(bookID, rows, left)
		if err != nil {
			return nil, err
		}
		if void, err = authormerge.Step(st, opID, row); err != nil {
			return nil, fmt.Errorf("journal: %w", err)
		}
		return left, nil
	})
	if err != nil {
		if void != nil {
			_ = void()
		}
		return bookUnchanged, err
	}
	if void == nil {
		return bookUnchanged, nil
	}
	return orphanCleared, nil
}

// rewriteBook journals and writes change's narrator list and text on one book.
// It reports whether it wrote. The book is marked for write-back, so its files
// get the new reader.
func rewriteBook(ctx context.Context, st Store, opID, bookID string, lock func(context.Context, string) (func(), error),
	change func(rows []database.BookNarrator, text string) ([]database.BookNarrator, string)) (bool, error) {
	if lock != nil {
		release, err := lock(ctx, bookID)
		if err != nil {
			return false, fmt.Errorf("lock: %w", err)
		}
		defer release()
	}
	var void func() error
	wrote := false
	_, _, err := st.ModifyBookCredits(bookID, func(b *database.Book, credits *database.BookCreditsEdit) error {
		beforeRows := append([]database.BookNarrator{}, credits.Narrators...)
		beforeText := ""
		if b.Narrator != nil {
			beforeText = *b.Narrator
		}
		afterRows, afterText := change(beforeRows, beforeText)
		if undo.SameNarratorRows(beforeRows, afterRows) && afterText == beforeText {
			return database.ErrSkipBookWrite
		}
		row, err := undo.NewNarratorMergeCreditsRow(bookID,
			undo.NarratorCredits{Narrator: beforeText, Narrators: &beforeRows},
			undo.NarratorCredits{Narrator: afterText, Narrators: &afterRows})
		if err != nil {
			return err
		}
		v, err := authormerge.Step(st, opID, row)
		if err != nil {
			return fmt.Errorf("journal: %w", err)
		}
		void = v
		credits.Narrators = afterRows
		if afterText != beforeText {
			t := afterText
			b.Narrator = &t
		}
		was := *b
		database.MarkTagChanges(&was, b, true)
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

// ReplaceNarrator returns rows with loserID credited as keepID instead. A row
// for loserID on a book that already credits keepID is dropped (one person is
// credited once); order and roles are kept.
func ReplaceNarrator(rows []database.BookNarrator, loserID, keepID int) []database.BookNarrator {
	out := make([]database.BookNarrator, 0, len(rows))
	hasKeep := false
	for _, r := range rows {
		if r.NarratorID == keepID {
			hasKeep = true
		}
	}
	for _, r := range rows {
		if r.NarratorID == loserID {
			if hasKeep {
				continue
			}
			r.NarratorID = keepID
			hasKeep = true
		}
		out = append(out, r)
	}
	return out
}

// ReplaceNarratorText respells the loser in a narrator credit string as the
// keeper: every piece (util.SplitCreditPieces) that names the loser, by
// util.FoldKey, becomes keepName, and a piece repeated by the respelling is
// dropped. A credit that does not name the loser is returned unchanged, so a
// credit the splitter cannot read ("Read by X") is left as it is.
func ReplaceNarratorText(text, loserName, keepName string) string {
	if strings.TrimSpace(text) == "" {
		return text
	}
	lf := util.FoldKey(loserName)
	if lf == "" {
		return text
	}
	pieces := util.SplitCreditPieces(text)
	hit := false
	for _, p := range pieces {
		if util.FoldKey(p) == lf {
			hit = true
			break
		}
	}
	if !hit {
		return text
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(pieces))
	comma := false
	for _, p := range pieces {
		if util.FoldKey(p) == lf {
			p = keepName
		}
		k := util.FoldKey(p)
		if k != "" && seen[k] {
			continue
		}
		seen[k] = true
		if strings.Contains(p, ",") {
			comma = true
		}
		out = append(out, strings.TrimSpace(p))
	}
	sep := ", "
	if comma {
		// A "Surname, Given" piece would be cut in two by a comma join.
		sep = " & "
	}
	return strings.Join(out, sep)
}

// spellsDifferently reports whether text credits name, by util.FoldKey, in a
// spelling other than keepName.
func spellsDifferently(text, name, keepName string) bool {
	f := util.FoldKey(name)
	if f == "" {
		return false
	}
	for _, p := range util.SplitCreditPieces(text) {
		if util.FoldKey(p) == f && strings.TrimSpace(p) != keepName {
			return true
		}
	}
	return false
}
