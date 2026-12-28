// file: internal/plugins/maintenance/author_conflict_fixer.go
// guid: 0fbee6ee-ac19-4675-8145-389a3ccb9e35

package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/authorcredit"
	"github.com/falkcorp/audiobook-organizer/internal/authorevidence"
	"github.com/falkcorp/audiobook-organizer/internal/authority"
	"github.com/falkcorp/audiobook-organizer/internal/authorjunk"
	"github.com/falkcorp/audiobook-organizer/internal/authorname"
	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/personname"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
	"github.com/falkcorp/audiobook-organizer/internal/util"
)

// --- Repairs lane: books whose author fields disagree ---
//
// WHY. The author -> books index is trusted only when every listable book's
// AuthorID is named by its credit list. The credits backfill writes the cases it
// can prove and files the rest to review, because choosing between two authors
// needs evidence it does not read. This fixer reads it.
//
// WHAT A ROW IS. One book (row id = book id) the credits backfill files under one
// of three classes, decided by the backfill's own planAuthorSide so there is one
// definition of each:
//
//   - author_id_snapshot_conflict: AuthorID and the Book.Author snapshot name
//     different authors;
//   - author_id_not_primary: AuthorID is credited, but another author is first;
//   - author_id_duplicate_name_in_join: the list credits AuthorID's author under
//     a second record of the same name.
//
// WHO WINS is authorevidence.Decide over AuthorID, every author-role credit and
// the snapshot. Two records of one name on one book are first read as one person
// (sameNameRecord); if that ends the disagreement no evidence is needed.
//
// WHAT IS WRITTEN. The winner becomes position 0, AuthorID and the snapshot, in
// one commit with one undo row. Every other credited author keeps its place
// after the winner; only the losing record of a same-name pair and a stand-in
// (isStandInFor) leave the list. Between two credited co-authors a file tag alone
// decides nothing: the row is held and AuthorID stays (coAuthors). A losing AuthorID that was never credited is credited only
// when the applied metadata lists it too. No author record is merged: the row is
// flagged author_records_to_merge. The author field is never locked, so a row
// whose winner the file tags do not name says "tag disagrees": the next scan may
// read the tag back.
//
// Every row is a review row. Undo with the apply operation's revert, which puts
// back the credits, AuthorID and the snapshot exactly.

const authorConflictFixerID = "maintenance.resolve-author-conflicts"

const (
	// authorConflictSkipUndecided: a tie, or no evidence.
	authorConflictSkipUndecided = "skipped_no_author_evidence"
	// authorConflictSkipCoAuthors: two credited writers, and only a file tag says
	// who comes first. Taggers list co-authors in any order, so AuthorID stands
	// (owner decision 2026-12-23).
	authorConflictSkipCoAuthors = "skipped_co_author_order"
	// authorConflictSkipCombined: a candidate is a record of several people,
	// which repair-combined-author-credits splits first.
	authorConflictSkipCombined = "skipped_combined"
	// authorConflictSkipNone: what a re-plan reports for a book that no longer
	// disagrees. A plan never lists one.
	authorConflictSkipNone = "skipped_no_conflict"

	authorConflictFlagTagDisagrees = "tag_disagrees"
	// authorConflictFlagTagOnly: only the file tags name the winner. A tag can
	// hold a reader or the writer of a foreword, so check these one by one.
	authorConflictFlagTagOnly      = "decided_by_file_tag"
	authorConflictFlagReidentify   = "books_to_reidentify"
	authorConflictFlagMergeRecords = "author_records_to_merge"
)

// authorConflictClasses are the backfill review classes this fixer owns.
var authorConflictClasses = []string{cbAuthorIDSnapshotConflict, ccAuthorIDNotPrimary, cbAuthorIDDuplicateName}

type authorConflictFixer struct {
	p *Plugin

	idxMu      sync.Mutex
	idx        *authorConflictIndex
	idxBuiltAt time.Time
}

func newAuthorConflictFixer(p *Plugin) *authorConflictFixer { return &authorConflictFixer{p: p} }

var _ repairs.Fixer = (*authorConflictFixer)(nil)

func (f *authorConflictFixer) ID() string { return authorConflictFixerID }

// ITunesDatabaseOnly: only the book row and its credits are written, no file.
func (f *authorConflictFixer) ITunesDatabaseOnly() bool { return true }
func (f *authorConflictFixer) Title() string            { return "Pick the right main author" }
func (f *authorConflictFixer) Description() string {
	return "Books whose main author, credit list and stored author name do not agree on who wrote them. The winner is " +
		"picked by evidence: the author the applied Audible metadata lists (by Audible author id, then by name), " +
		"then the author the file tags name. It becomes the first credit and the main author; co-authors stay. " +
		"The same person credited under two records of one name is reduced to one of them (the records themselves " +
		"are not merged). Co-authors only the file tags would reorder, ties, books with no evidence, combined names, user-locked authors and Doctor Who / Big " +
		"Finish / Torchwood are listed, not changed. Every row is a review row. Undo with the apply operation's revert."
}

// Meta implements repairs.Fixer.
func (f *authorConflictFixer) Meta() repairs.Meta {
	return repairs.Meta{
		Group:   repairs.GroupAuthors,
		Rank:    3,
		Summary: "Picks the right main author where a book's records disagree.",
	}
}

// authorConflictIndex is the census's frozen author snapshot, the live records
// per name fold, and the authority lists.
type authorConflictIndex struct {
	*creditCensusIndex
	perFold   map[string]int
	authority authority.Lookup
}

func (idx *authorConflictIndex) live(foldKey string) int { return idx.perFold[foldKey] }

func (f *authorConflictFixer) stores(ctx context.Context) (OpsStore, creditCensusStore, error) {
	store := f.p.fixerStores(ctx).OpsStore()
	if store == nil {
		return nil, nil, errors.New("database not initialized")
	}
	cs, ok := database.AsCapability[creditCensusStore](store)
	if !ok {
		return nil, nil, fmt.Errorf("%s: store %T cannot list books and credits", authorConflictFixerID, store)
	}
	return store, cs, nil
}

// buildIndex builds the author index. await waits for an authority snapshot in
// flight (Plan); a re-plan runs under the scan stand-down and must not block.
func (f *authorConflictFixer) buildIndex(ctx context.Context, store OpsStore, cs creditCensusStore, await bool) (*authorConflictIndex, error) {
	census, err := buildCreditCensusIndex(cs)
	if err != nil {
		return nil, err
	}
	idx := &authorConflictIndex{creditCensusIndex: census, perFold: make(map[string]int, len(census.authors))}
	for _, a := range census.authors {
		if k := util.FoldKey(a.Name); k != "" {
			idx.perFold[k]++
		}
	}
	if await {
		idx.authority, _ = authorcredit.AwaitAuthority(ctx, store)
	} else {
		idx.authority, _ = authorcredit.CurrentAuthority(store)
	}
	return idx, nil
}

// Plan lists every live book in one of authorConflictClasses.
func (f *authorConflictFixer) Plan(ctx context.Context, _ json.RawMessage, rep repairs.Reporter) ([]repairs.Row, error) {
	store, cs, err := f.stores(ctx)
	if err != nil {
		return nil, err
	}
	idx, err := f.buildIndex(ctx, store, cs, true)
	if err != nil {
		return nil, err
	}
	f.idxMu.Lock()
	f.idx, f.idxBuiltAt = idx, time.Now()
	f.idxMu.Unlock()
	ids, err := cs.ListBookIDs()
	if err != nil {
		return nil, fmt.Errorf("list books: %w", err)
	}
	sort.Strings(ids)
	// Each worker writes only rows[i] and keep[i] for its own i; idx is read-only.
	rows := make([]repairs.Row, len(ids))
	keep := make([]bool, len(ids))
	var done atomic.Int64
	runErr := taskkit.RunItems(ctx, rep, indexesOf(len(ids)), func(_ context.Context, i int) error {
		defer done.Add(1)
		r, ok, eerr := f.evaluate(store, idx, ids[i])
		if eerr != nil {
			r = repairs.Row{RowID: ids[i], BookIDs: []string{ids[i]}, Skipped: "error",
				SkipReason: eerr.Error(), Reason: eerr.Error(), Risk: repairs.RiskReview}
			r.Fingerprint = fingerprintStrings("error", ids[i], eerr.Error())
			ok = true
		}
		rows[i], keep[i] = r, ok
		return nil
	}, taskkit.ItemsOptions{
		Concurrency: titleRepairWorkers(),
		ErrMode:     taskkit.ErrModeCollect,
		Label:       func(_, total int) string { return fmt.Sprintf("Author conflicts: books %d/%d", done.Load(), total) },
	})
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if runErr != nil {
		return nil, runErr
	}
	out := make([]repairs.Row, 0)
	for i := range rows {
		if keep[i] {
			out = append(out, rows[i])
		}
	}
	return out, nil
}

// Replan decides the book again; a book that no longer disagrees comes back
// skipped with another fingerprint.
func (f *authorConflictFixer) Replan(ctx context.Context, _ json.RawMessage, planned repairs.Row, _ repairs.Reporter) (repairs.Row, error) {
	store, cs, err := f.stores(ctx)
	if err != nil {
		return repairs.Row{}, err
	}
	f.idxMu.Lock()
	defer f.idxMu.Unlock()
	if f.idx == nil || time.Since(f.idxBuiltAt) >= combinedIndexTTL {
		idx, ierr := f.buildIndex(ctx, store, cs, false)
		if ierr != nil {
			return repairs.Row{}, ierr
		}
		f.idx, f.idxBuiltAt = idx, time.Now()
	}
	r, _, err := f.evaluate(store, f.idx, planned.RowID)
	return r, err
}

// authorConflictDecision travels from Replan to Apply in Row.Detail.
type authorConflictDecision struct {
	primary  *int
	snapshot *database.Author
	credits  []database.BookAuthor
	next     []database.BookAuthor
	winner   database.Author
}

// conflictClass is the class of authorConflictClasses the credits backfill files
// the book under, "" for none.
func conflictClass(idx *creditCensusIndex, b *database.Book, credits []database.BookAuthor) (string, error) {
	classes, err := classifyCreditBook(idx, b, credits, nil)
	if err != nil {
		return "", err
	}
	has := make(map[string]bool, len(classes))
	for _, c := range classes {
		has[c] = true
	}
	var plan cbPlan
	if _, _, err := planAuthorSide(idx, &plan, b, credits, has); err != nil {
		return "", err
	}
	for _, c := range authorConflictClasses {
		if slices.Contains(plan.reviews, c) {
			return c, nil
		}
	}
	return "", nil
}

// evaluate decides one book. ok is false for a book Plan leaves out.
func (f *authorConflictFixer) evaluate(store OpsStore, idx *authorConflictIndex, bookID string) (repairs.Row, bool, error) {
	none := func(kind, why string) (repairs.Row, bool, error) {
		return repairs.Row{RowID: bookID, BookIDs: []string{bookID}, Skipped: kind, SkipReason: why, Reason: why,
			Risk: repairs.RiskReview, Fingerprint: fingerprintStrings(kind, bookID)}, false, nil
	}
	b, err := store.GetBookByID(bookID)
	if err != nil {
		return repairs.Row{}, false, fmt.Errorf("read book %s: %w", bookID, err)
	}
	if b == nil || b.IsRetired() {
		return none(junkSkipGone, "the book no longer exists")
	}
	credits, err := store.GetBookAuthors(bookID)
	if err != nil {
		return repairs.Row{}, false, fmt.Errorf("read credits of %s: %w", bookID, err)
	}
	class, err := conflictClass(idx.creditCensusIndex, b, credits)
	if err != nil {
		return repairs.Row{}, false, err
	}
	if class == "" {
		return none(authorConflictSkipNone, "the book's author fields no longer disagree")
	}

	c, err := gatherConflict(idx.creditCensusIndex, b, credits)
	if err != nil {
		return repairs.Row{}, false, err
	}
	r := repairs.Row{RowID: bookID, BookIDs: []string{bookID}, Title: b.Title, Class: class, Risk: repairs.RiskReview,
		Author: c.name(c.primary), Current: map[string]string{"primary": c.name(c.primary), "credits": c.show(credits)}}
	fp := []string{bookID, class, strconv.Itoa(*b.AuthorID)}
	if b.Author != nil {
		r.Current["stored name"] = b.Author.Name
		fp = append(fp, "snap", strconv.Itoa(b.Author.ID), b.Author.Name)
	}
	for _, ba := range credits {
		fp = append(fp, fmt.Sprintf("%d:%s:%d", ba.AuthorID, ba.Role, ba.Position))
	}
	finish := func(kind, why string) (repairs.Row, bool, error) {
		r.Skipped, r.SkipReason, r.Reason = kind, why, why
		r.Fingerprint = fingerprintStrings(append(fp, "skip", kind, why)...)
		return r, true, nil
	}

	if locked, lerr := authorUserLocked(store, bookID); lerr != nil {
		return repairs.Row{}, false, lerr
	} else if locked {
		return finish(junkSkipUserLocked, "the author carries a user override; it is never rewritten")
	}
	for _, a := range c.cands {
		if idx.looksCombined(a.Name) {
			return finish(authorConflictSkipCombined, fmt.Sprintf("%q (id %d) joins several authors; repair-combined-author-credits splits it first", a.Name, a.ID))
		}
	}
	if skip, why, serr := swapStaleSeriesHold(store, bookID); serr != nil {
		return repairs.Row{}, false, serr
	} else if skip != "" {
		return finish(skip, why)
	}
	ev, err := authorevidence.Read(store, b)
	if err != nil {
		return repairs.Row{}, false, err
	}

	// Two records of one name on one book are one person: keep one.
	join := credits
	for _, group := range c.sameName() {
		keep, why := sameNameRecord(group, ev, credits, idx)
		if keep == 0 {
			return finish(authorConflictSkipUndecided, why)
		}
		for _, a := range group {
			if a.ID != keep {
				join = replaceCredit(join, a.ID, keep)
				c.replace(a.ID, keep)
				r.Flags = append(r.Flags, authorConflictFlagMergeRecords)
				r.Evidence = append(r.Evidence, fmt.Sprintf("%q is in the library twice (ids %d and %d); %s. Merge the two records in Review, Authors", a.Name, keep, a.ID, why))
			}
		}
	}

	v := authorevidence.Verdict{Winner: c.agreed(join)}
	if v.Winner == 0 {
		v = authorevidence.Decide(c.evidenceCandidates(), ev, idx.live, idx.authority)
	}
	if v.Winner == 0 {
		var names []string
		for _, a := range c.cands {
			names = append(names, fmt.Sprintf("%q (id %d)", a.Name, a.ID))
		}
		return finish(authorConflictSkipUndecided, fmt.Sprintf("nothing decides between %s: %s", strings.Join(names, ", "), v.Why))
	}

	winner, _, err := idx.resolveAuthor(v.Winner)
	if err != nil {
		return repairs.Row{}, false, err
	}
	if v.Tier == authorevidence.TierTag && c.primary != winner.ID && c.coAuthors(join, winner, idx.authority) {
		return finish(authorConflictSkipCoAuthors, fmt.Sprintf("%q and %q are both credited; %s, and a file tag does not decide which co-author comes first",
			c.name(c.primary), winner.Name, v.Why))
	}
	d := &authorConflictDecision{primary: b.AuthorID, snapshot: b.Author, credits: credits,
		winner: database.Author{ID: winner.ID, Name: winner.Name}}
	keepLoser := c.primary != winner.ID && !isStandInFor(c.name(c.primary), winner.Name) &&
		slices.ContainsFunc(ev.Applied.Authors, func(l authorevidence.Listed) bool {
			return util.FoldKey(l.Name) == util.FoldKey(c.name(c.primary))
		})
	d.next = conflictCredits(bookID, join, winner.ID, c.primary, keepLoser, func(id int) bool { return isStandInFor(c.name(id), winner.Name) })

	r.Proposed = map[string]string{"primary": winner.Name, "credits": c.show(d.next)}
	if v.Why != "" {
		r.Evidence = append(r.Evidence, v.Why)
		r.Reason = fmt.Sprintf("the main author is %q: %s", winner.Name, v.Why)
	} else {
		r.Reason = fmt.Sprintf("the main author is %q, credited under one record", winner.Name)
	}
	if c.primary != winner.ID && !slices.ContainsFunc(d.next, func(ba database.BookAuthor) bool { return ba.AuthorID == c.primary }) {
		r.Reason += fmt.Sprintf("; %q was the main author without a credit and is dropped", c.name(c.primary))
	}
	if v.TagDisagrees {
		r.Reason += "; tag disagrees, so the next scan may read the tag's author back"
		r.Flags = append(r.Flags, authorConflictFlagTagDisagrees)
	}
	if v.Tier == authorevidence.TierTag {
		r.Flags = append(r.Flags, authorConflictFlagTagOnly)
	}
	after := *b
	after.AuthorID, after.Author = &d.winner.ID, &d.winner
	if database.SearchIdentityChanged(store.GetAuthorByID, b, &after) {
		r.Flags = append(r.Flags, authorConflictFlagReidentify)
	}
	r.Detail = d
	r.Fingerprint = fingerprintStrings(append(fp, "win", strconv.Itoa(winner.ID), winner.Name, c.show(d.next))...)
	return r, true, nil
}

// conflictFields is a book's author fields resolved to live records.
type conflictFields struct {
	primary  int // AuthorID's record
	snapshot int // the snapshot's record, 0 when it names none
	cands    []database.Author
}

// gatherConflict resolves AuthorID, every author-role credit and the snapshot. A
// snapshot with no usable id counts by its name when exactly one live record
// carries it.
func gatherConflict(idx *creditCensusIndex, b *database.Book, credits []database.BookAuthor) (*conflictFields, error) {
	c := &conflictFields{}
	add := func(id int) (int, error) {
		a, state, err := idx.resolveAuthor(id)
		if err != nil || state == authorDangling {
			return 0, err
		}
		if !slices.ContainsFunc(c.cands, func(x database.Author) bool { return x.ID == a.ID }) {
			c.cands = append(c.cands, a)
		}
		return a.ID, nil
	}
	var err error
	if c.primary, err = add(*b.AuthorID); err != nil {
		return nil, err
	}
	for _, ba := range database.NormalizeBookAuthors(credits, nil) {
		if database.IsAuthorCreditRole(ba.Role) {
			if _, err := add(ba.AuthorID); err != nil {
				return nil, err
			}
		}
	}
	if b.Author == nil {
		return c, nil
	}
	if b.Author.ID > 0 {
		if c.snapshot, err = add(b.Author.ID); err != nil {
			return nil, err
		}
	}
	if key := util.FoldKey(b.Author.Name); c.snapshot == 0 && key != "" {
		match := 0
		for id, a := range idx.authors {
			if util.FoldKey(a.Name) != key {
				continue
			}
			if match != 0 {
				return c, nil
			}
			match = id
		}
		if match != 0 {
			c.snapshot, err = add(match)
		}
	}
	return c, err
}

func (c *conflictFields) name(id int) string {
	for _, a := range c.cands {
		if a.ID == id {
			return a.Name
		}
	}
	return fmt.Sprintf("author %d", id)
}

func (c *conflictFields) show(credits []database.BookAuthor) string {
	out := make([]string, len(credits))
	for i, ba := range credits {
		out[i] = fmt.Sprintf("%s @%d", c.name(ba.AuthorID), ba.Position)
	}
	return strings.Join(out, ", ")
}

// sameName is the candidates that share a name with another one, by name.
func (c *conflictFields) sameName() [][]database.Author {
	byKey := map[string][]database.Author{}
	var keys []string
	for _, a := range c.cands {
		k := util.FoldKey(a.Name)
		if k == "" {
			continue
		}
		if len(byKey[k]) == 0 {
			keys = append(keys, k)
		}
		byKey[k] = append(byKey[k], a)
	}
	var out [][]database.Author
	for _, k := range keys {
		if len(byKey[k]) > 1 {
			out = append(out, byKey[k])
		}
	}
	return out
}

// replace makes keep stand for gone in AuthorID and the snapshot. gone stays
// listed so the row can still name it.
func (c *conflictFields) replace(gone, keep int) {
	if c.primary == gone {
		c.primary = keep
	}
	if c.snapshot == gone {
		c.snapshot = keep
	}
	c.cands = slices.DeleteFunc(slices.Clone(c.cands), func(a database.Author) bool { return a.ID == gone })
}

// agreed is the author AuthorID, the first credit and the snapshot all name, 0
// when they differ or the author is nobody's name ("Audiobook").
func (c *conflictFields) agreed(join []database.BookAuthor) int {
	if c.primary == 0 || (c.snapshot != 0 && c.snapshot != c.primary) || !authorevidence.NamesPerson(c.name(c.primary)) {
		return 0
	}
	for _, ba := range database.NormalizeBookAuthors(join, nil) {
		if database.IsAuthorCreditRole(ba.Role) {
			if ba.AuthorID != c.primary {
				return 0
			}
			break
		}
	}
	return c.primary
}

// coAuthors reports whether AuthorID's author and winner are two writers the
// book credits. An editor, a known reader, a stand-in and winner's own name with
// a role behind it ("Ann Leckie - author") are not a second writer.
func (c *conflictFields) coAuthors(join []database.BookAuthor, winner database.Author, lookup authority.Lookup) bool {
	name := c.name(c.primary)
	credited := func(id int) bool {
		return slices.ContainsFunc(join, func(ba database.BookAuthor) bool {
			return ba.AuthorID == id && database.IsAuthorCreditRole(ba.Role)
		})
	}
	if !credited(c.primary) || !credited(winner.ID) {
		return false
	}
	if _, role := metadata.ClassifyContributor(name); role != metadata.RoleAuthor {
		return false
	}
	bare, _, _ := strings.Cut(name, " - ")
	return util.FoldKey(bare) != util.FoldKey(winner.Name) &&
		authorevidence.NamesPerson(name) && !authorevidence.OnlyNarrates(lookup, name)
}

func (c *conflictFields) evidenceCandidates() []authorevidence.Candidate {
	var out []authorevidence.Candidate
	for _, a := range c.cands {
		if !authorname.IsPlaceholder(a.Name) {
			out = append(out, authorevidence.Candidate{ID: a.ID, Name: a.Name, ASINs: a.ASINs})
		}
	}
	return out
}

// isStandInFor reports whether name is a credit that says nothing beside winner:
// a stand-in ("Unknown Author", "Audiobook", "Various"), or winner's own name
// behind a tagger's mark ("zzJim Butcher"). A title or a studio credited as an
// author is left for the junk-author fixer.
func isStandInFor(name, winner string) bool {
	if ok, why := personname.IsPlausibleAuthorName(name); !ok && why == personname.RejectPlaceholder {
		return true
	}
	clean, ok := authorjunk.CleanedName(name)
	return ok && util.FoldKey(clean) == util.FoldKey(winner)
}

// sameNameRecord picks which record of one name a book keeps, 0 when the group
// may be different people. The applied metadata's Audible author id decides;
// else the only record that has an Audible id; else, when no record has one and
// the library holds no third record of the name, the one the book credits.
func sameNameRecord(group []database.Author, ev authorevidence.Evidence, credits []database.BookAuthor, idx *authorConflictIndex) (int, string) {
	var withID []database.Author
	for _, a := range group {
		for _, l := range ev.Applied.Authors {
			if l.ASIN != "" && slices.Contains(a.ASINs, l.ASIN) {
				return a.ID, fmt.Sprintf("the applied metadata lists Audible author %s, which is id %d", l.ASIN, a.ID)
			}
		}
		if len(a.ASINs) > 0 {
			withID = append(withID, a)
		}
	}
	if n := idx.live(util.FoldKey(group[0].Name)); len(withID) > 1 || n > len(group) {
		return 0, fmt.Sprintf("%d authors in the library are named %q, and nothing says which one this book means", max(n, len(group)), group[0].Name)
	}
	if len(withID) == 1 {
		return withID[0].ID, fmt.Sprintf("id %d carries the Audible author id", withID[0].ID)
	}
	for _, ba := range database.NormalizeBookAuthors(credits, nil) {
		if database.IsAuthorCreditRole(ba.Role) && slices.ContainsFunc(group, func(a database.Author) bool { return a.ID == ba.AuthorID }) {
			return ba.AuthorID, fmt.Sprintf("the book already credits id %d", ba.AuthorID)
		}
	}
	return 0, fmt.Sprintf("%q is in the library twice and the book credits neither record", group[0].Name)
}

// replaceCredit moves gone's author-role credits to keep. Other roles are left.
func replaceCredit(join []database.BookAuthor, gone, keep int) []database.BookAuthor {
	out := slices.Clone(join)
	for i := range out {
		if out[i].AuthorID == gone && database.IsAuthorCreditRole(out[i].Role) {
			out[i].AuthorID = keep
		}
	}
	return out
}

// conflictCredits is the credit list with winner first. The others keep their
// order, each author credited once; placeholders leave the list, and loser (an
// AuthorID with no credit) joins it after the winner only when keepLoser.
func conflictCredits(bookID string, join []database.BookAuthor, winner, loser int, keepLoser bool, placeholder func(int) bool) []database.BookAuthor {
	first := database.BookAuthor{BookID: bookID, AuthorID: winner, Role: "author"}
	credited := map[int]bool{winner: true}
	var rest []database.BookAuthor
	for _, ba := range database.NormalizeBookAuthors(slices.Clone(join), nil) {
		if !database.IsAuthorCreditRole(ba.Role) {
			rest = append(rest, ba)
			continue
		}
		if ba.AuthorID == winner && first.Position == 0 {
			first.Role = ba.Role
		}
		if credited[ba.AuthorID] || placeholder(ba.AuthorID) {
			continue
		}
		credited[ba.AuthorID] = true
		rest = append(rest, ba)
	}
	out := []database.BookAuthor{first}
	if keepLoser && !credited[loser] {
		out = append(out, database.BookAuthor{BookID: bookID, AuthorID: loser, Role: "author"})
	}
	out = append(out, rest...)
	for i := range out {
		out[i].Position = i
	}
	return out
}

// Writes implements repairs.Fixer: ModifyBookAndCredits: the book row and its credit junction (authors), journaled (operations).
func (f *authorConflictFixer) Writes() []bookres.Resource {
	return []bookres.Resource{bookres.Authors, bookres.Operations}
}

// Apply writes one fresh row in one commit: the credit list, AuthorID and the
// snapshot, only while all three are what the row was decided from.
func (f *authorConflictFixer) Apply(ctx context.Context, w *repairs.Writer, fresh repairs.Row) error {
	d, ok := fresh.Detail.(*authorConflictDecision)
	if !ok || d == nil {
		return fmt.Errorf("%s: row %s carries no decision", authorConflictFixerID, fresh.RowID)
	}
	store, _, err := f.stores(ctx)
	if err != nil {
		return err
	}
	id := fresh.RowID
	winner, err := store.GetAuthorByID(d.winner.ID)
	if err != nil {
		return fmt.Errorf("read author %d: %w", d.winner.ID, err)
	}
	if winner == nil || winner.ID != d.winner.ID {
		return fmt.Errorf("%w: book %s: author %q (id %d) is gone", repairs.ErrChangedSincePlan, id, d.winner.Name, d.winner.ID)
	}
	_, err = w.ModifyBookAndCredits(id, func(b *database.Book, credits *database.BookCreditsEdit) (repairs.UndoEntry, error) {
		if lerr := repairs.CheckLive(b); lerr != nil {
			return repairs.UndoEntry{}, lerr
		}
		if !sameIntPtr(b.AuthorID, d.primary) || !sameAuthorObject(b.Author, d.snapshot) || !undo.SameJunction(credits.Authors, d.credits) {
			return repairs.UndoEntry{}, fmt.Errorf("%w: book %s author fields changed", repairs.ErrChangedSincePlan, id)
		}
		if locked, lerr := authorUserLocked(store, id); lerr != nil {
			return repairs.UndoEntry{}, lerr
		} else if locked {
			return repairs.UndoEntry{}, fmt.Errorf("%w: book %s author was locked since the plan", repairs.ErrChangedSincePlan, id)
		}
		old, nv, jerr := authorFieldsUndo(b.AuthorID, b.Author, credits.Authors, winner.ID, d.next)
		if jerr != nil {
			return repairs.UndoEntry{}, fmt.Errorf("encode author fields of %s: %w", id, jerr)
		}
		wid, wa := winner.ID, database.Author{ID: winner.ID, Name: winner.Name}
		b.AuthorID, b.Author = &wid, &wa
		credits.Authors = slices.Clone(d.next)
		return repairs.UndoEntry{ChangeType: undo.ChangeTypeJunkAuthorCredits, Field: "book_authors", Old: old, New: nv}, nil
	})
	return err
}

// authorFieldsUndo encodes a junk_author_credits undo row for a write of a book's
// AuthorID, snapshot and credit list together. The snapshot is recorded, so the
// revert puts back the exact object and not the record AuthorID names.
func authorFieldsUndo(primary *int, snapshot *database.Author, credits []database.BookAuthor, winner int, next []database.BookAuthor) (string, string, error) {
	before, err := json.Marshal(undo.TitleRelinkCreditsSnapshot{AuthorID: primary, Credits: credits, Author: snapshot, AuthorKnown: true})
	if err != nil {
		return "", "", err
	}
	after := slices.Clone(next)
	move, err := json.Marshal(undo.JunkAuthorCreditsMove{FromAuthorID: *primary, IntoAuthorID: winner,
		PrimaryAfter: &winner, PrimaryChanged: true, CreditsAfter: &after})
	return string(before), string(move), err
}
