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
	"github.com/falkcorp/audiobook-organizer/internal/dedup"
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
	// paired by the looser author matcher (initials, a dropped middle name, a
	// surname alone) and need a person to look before merging; the page's
	// "Merge all" covers exact groups only.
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
	return authorname.IsPlaceholderAuthor(name) || placeholderNames[util.FoldKey(name)]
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

// FindDuplicates groups the store's narrators. Two narrators join a group when
// their names fold to the same key (util.FoldKey: case, accents, spacing and
// punctuation folded, so "R.C. Bray" and "R. C. Bray" are one key) or when the
// author matcher (dedup.FindDuplicateAuthors: initials, "Last, First",
// near-identical spellings) pairs them. Groups are ordered by book count,
// largest first.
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
	byID := make(map[int]database.Narrator, len(narrators))
	parent := make(map[int]int, len(narrators))
	var find func(int) int
	find = func(x int) int {
		for parent[x] != x {
			parent[x] = parent[parent[x]]
			x = parent[x]
		}
		return x
	}
	union := func(a, b int) {
		ra, rb := find(a), find(b)
		if ra != rb {
			parent[max(ra, rb)] = min(ra, rb)
		}
	}
	byFold := map[string]int{}
	authors := make([]database.Author, 0, len(narrators))
	real := narrators[:0:0]
	for _, n := range narrators {
		if !IsPlaceholder(n.Name) {
			real = append(real, n)
		}
	}
	narrators = real
	for _, n := range narrators {
		byID[n.ID] = n
		parent[n.ID] = n.ID
		authors = append(authors, database.Author{ID: n.ID, Name: n.Name})
	}
	for _, n := range narrators {
		fold := util.FoldKey(n.Name)
		if fold == "" {
			continue
		}
		if first, ok := byFold[fold]; ok {
			union(first, n.ID)
		} else {
			byFold[fold] = n.ID
		}
	}
	for _, g := range dedup.FindDuplicateAuthors(authors, 0.9, func(id int) int { return counts[id] }) {
		for _, v := range g.Variants {
			union(g.Canonical.ID, v.ID)
		}
	}

	members := map[int][]Narrator{}
	for _, n := range narrators {
		r := find(n.ID)
		members[r] = append(members[r], Narrator{ID: n.ID, Name: n.Name, BookCount: counts[n.ID]})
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
	GetNarratorByID(id int) (*database.Narrator, error)
	CountNarratorBookLinks(narratorID int) (int, error)
	DeleteNarrator(id int) error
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
	KeepID       int      `json:"keep_id"`
	KeepName     string   `json:"keep_name"`
	Requested    int      `json:"requested"`
	Merged       int      `json:"merged"`
	AlreadyGone  int      `json:"already_gone"`
	BooksUpdated int      `json:"books_updated"`
	MergedIDs    []int    `json:"merged_ids,omitempty"`
	Failures     []string `json:"failures,omitempty"`
}

// Merge folds mergeIDs into keepID: every book that credits a merged-away
// narrator gets the kept one instead (list and narrator text, one commit per
// book, journaled first as a narrator_merge_credits row), then the merged-away
// narrator, once no book credits it, is journaled (narrator_merge_delete) and
// deleted. Narrators are done one after another; one narrator's books are
// rewritten by a bounded pool, each book by exactly one worker. A book or
// narrator that fails is named in Failures and the rest go on; the error return
// is for a merge that could not start.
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
				changed, berr := mergeBook(ctx, st, opID, bookID, *loser, *keep, opts.LockBook)
				mu.Lock()
				defer mu.Unlock()
				if berr != nil {
					res.Failures = append(res.Failures, fmt.Sprintf("%s on book %s: %v", loser.Name, bookID, berr))
				} else if changed {
					res.BooksUpdated++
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
	if opts.Progress != nil {
		opts.Progress(len(ids), len(ids), fmt.Sprintf("Merged %d narrator(s) into %s", res.Merged, keep.Name))
	}
	return res, nil
}

// mergeBook replaces loser with keep on one book. It reports whether it wrote.
func mergeBook(ctx context.Context, st Store, opID, bookID string, loser, keep database.Narrator,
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
	_, _, err := st.ModifyBookCredits(bookID, func(b *database.Book, credits *database.BookCreditsEdit) error {
		beforeRows := append([]database.BookNarrator(nil), credits.Narrators...)
		afterRows := ReplaceNarrator(beforeRows, loser.ID, keep.ID)
		beforeText := ""
		if b.Narrator != nil {
			beforeText = *b.Narrator
		}
		afterText := ReplaceNarratorText(beforeText, loser.Name, keep.Name)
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
