// file: internal/plugins/maintenance/author_id_repair_dangling.go
// guid: 25b71c09-5e43-4354-8492-720968e08456

package maintenance

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/falkcorp/audiobook-organizer/internal/applygate"
	"github.com/falkcorp/audiobook-organizer/internal/authorcredit"
	"github.com/falkcorp/audiobook-organizer/internal/authorevidence"
	"github.com/falkcorp/audiobook-organizer/internal/authority"
	"github.com/falkcorp/audiobook-organizer/internal/authorname"
	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
	"github.com/falkcorp/audiobook-organizer/internal/util"
)

// --- author-id-repair, phase (a): books that name an author with no live record ---

// Why phase (a) picked the author it picked.
const (
	authorIDRepairReasonMerged   = "follow_merge"
	authorIDRepairReasonEvidence = "evidence"
	authorIDRepairReasonOnly     = "only_live_candidate"
	authorIDRepairReasonPath     = "folder_name"
	authorIDRepairReasonUnknown  = "unknown_author_fallback"
	authorIDRepairReasonCredits  = "credits_only"
)

// Phase-(a) outcomes beyond the scalar repoint's.
const (
	// authorIDRepairCreditsRepaired: AuthorID was fine, the credit list was not.
	authorIDRepairCreditsRepaired = "credits_repaired"
	// authorIDRepairHeldUndecided: several live authors, or evidence naming one
	// with no record, and nothing that decides.
	authorIDRepairHeldUndecided = "held_undecided"
	// authorIDRepairHeldLocked: the user locked the author.
	authorIDRepairHeldLocked = "held_user_locked"
	// authorIDRepairHeldNotAPerson: only the credit list needs repair, and the
	// main author it would be left with is nobody's name.
	authorIDRepairHeldNotAPerson = "held_main_author_not_a_person"
	// authorIDRepairHeldOwnerManual: a book the owner fixes by hand
	// (applygate.BookManualOnly).
	authorIDRepairHeldOwnerManual = "held_owner_manual"
)

// authorIDIndex is the author snapshot phase (a) decides from. Read-only once
// built, so the workers share it.
type authorIDIndex struct {
	live    map[int]database.Author
	byName  map[string][]int
	byASIN  map[string]int
	lists   authority.Lookup
	resolve func(id int) (*database.Author, error)
}

func newAuthorIDIndex(store authorIDRepairStore, lists authority.Lookup) (*authorIDIndex, error) {
	authors, err := store.GetAllAuthors()
	if err != nil {
		return nil, fmt.Errorf("author-id-repair: list authors: %w", err)
	}
	idx := &authorIDIndex{live: make(map[int]database.Author, len(authors)), byName: map[string][]int{}, byASIN: map[string]int{}, lists: lists}
	for _, a := range authors {
		idx.live[a.ID] = a
		if k := util.FoldKey(a.Name); k != "" {
			idx.byName[k] = append(idx.byName[k], a.ID)
		}
		for _, asin := range a.ASINs {
			idx.byASIN[strings.ToUpper(asin)] = a.ID
		}
	}
	// A tombstoned id answers its merge target, a dangling one nil. An error is
	// neither: treating it as dangling would drop a good credit.
	idx.resolve = func(id int) (*database.Author, error) {
		a, err := store.GetAuthorByID(id)
		if err != nil || a == nil || a.ID <= 0 {
			return nil, err
		}
		return a, nil
	}
	return idx, nil
}

func (idx *authorIDIndex) named(foldKey string) int { return len(idx.byName[foldKey]) }

// authorIDPlan is what phase (a) does to one book.
type authorIDPlan struct {
	reason string
	why    string
	// primary is the AuthorID to write; 0 with reason unknown_author_fallback
	// means the placeholder row, which may not exist yet.
	primary int
	// held is the outcome that says why nothing is written, "" to write.
	held string
	// credits is the credit list with every live row in place, before the
	// primary is put in it (creditsWith).
	credits        []database.BookAuthor
	creditsChanged bool
}

// planAuthorIDs decides one book whose AuthorID or credit list names an author
// with no live record. nil means there is nothing to repair.
func planAuthorIDs(store authorIDRepairStore, idx *authorIDIndex, b *database.Book, joins []database.BookAuthor) (*authorIDPlan, error) {
	p := &authorIDPlan{credits: joins}
	var kept []database.BookAuthor
	for _, ba := range joins {
		a, err := idx.resolve(ba.AuthorID)
		if err != nil {
			return nil, fmt.Errorf("read author %d: %w", ba.AuthorID, err)
		}
		if a == nil {
			p.creditsChanged = true
			continue
		}
		if a.ID != ba.AuthorID {
			ba.AuthorID, p.creditsChanged = a.ID, true
		}
		kept = append(kept, ba)
	}
	current, err := idx.resolve(*b.AuthorID)
	if err != nil {
		return nil, fmt.Errorf("read author %d: %w", *b.AuthorID, err)
	}
	if p.creditsChanged {
		p.credits = database.NormalizeBookAuthors(kept, nil)
	}
	switch {
	case current != nil && current.ID == *b.AuthorID:
		if !p.creditsChanged {
			return nil, nil
		}
		p.primary, p.reason = current.ID, authorIDRepairReasonCredits
		if authorname.IsPlaceholder(current.Name) || !authorevidence.NamesPerson(current.Name) {
			// Dropping the dead credits would leave, or write, that name as the
			// book's author. Its own fix (the junk-author fixer) comes first.
			p.held, p.reason, p.why = authorIDRepairHeldNotAPerson, "", fmt.Sprintf("the main author %q is not a person", current.Name)
		}
	case current != nil:
		p.primary, p.reason = current.ID, authorIDRepairReasonMerged
		p.why = fmt.Sprintf("author %d was merged into %q (id %d)", *b.AuthorID, current.Name, current.ID)
	default:
		if err := p.decideDangling(store, idx, b); err != nil {
			return nil, err
		}
	}
	if p.held == "" {
		locked, err := authorUserLocked(store, b.ID)
		if err != nil {
			return nil, err
		}
		if locked {
			p.held, p.why = authorIDRepairHeldLocked, "the user locked the author"
		}
	}
	return p, nil
}

// decideDangling picks the author of a book whose AuthorID names no record: the
// one the evidence names among the book's live credits and its stored author
// name, or the only one of them. With neither a credit nor a stored name, the
// author the applied metadata or the tags name wins when the library has that
// author, and when neither names anybody the one the book's folder is named for.
// The placeholder is the answer only when nothing names anybody and every file's
// tags have been read.
func (p *authorIDPlan) decideDangling(store authorIDRepairStore, idx *authorIDIndex, b *database.Book) error {
	ev, err := store.GetAuthorEvidence(b)
	if err != nil {
		return fmt.Errorf("read the author evidence of %s: %w", b.ID, err)
	}
	var cands []authorevidence.Candidate
	add := func(id int) {
		a, ok := idx.live[id]
		if ok && !authorname.IsPlaceholder(a.Name) && !slices.ContainsFunc(cands, func(c authorevidence.Candidate) bool { return c.ID == id }) {
			cands = append(cands, authorevidence.Candidate{ID: a.ID, Name: a.Name, ASINs: a.ASINs})
		}
	}
	placeholder := 0
	for _, ba := range p.credits {
		if !database.IsAuthorCreditRole(ba.Role) {
			continue
		}
		if placeholder == 0 && authorname.IsPlaceholder(idx.live[ba.AuthorID].Name) {
			placeholder = ba.AuthorID
		}
		add(ba.AuthorID)
	}
	if b.Author != nil {
		snap, err := idx.resolve(b.Author.ID)
		if err != nil {
			return fmt.Errorf("read author %d: %w", b.Author.ID, err)
		}
		if snap != nil {
			add(snap.ID)
		} else if same := idx.byName[util.FoldKey(b.Author.Name)]; len(same) == 1 {
			add(same[0])
		}
	}
	credited := len(cands)
	if credited == 0 {
		for _, l := range ev.Applied.Authors {
			add(idx.byASIN[strings.ToUpper(l.ASIN)])
			for _, id := range idx.byName[util.FoldKey(l.Name)] {
				add(id)
			}
		}
		for _, names := range ev.Tags {
			for _, n := range names {
				for _, id := range idx.byName[util.FoldKey(n)] {
					add(id)
				}
			}
		}
	}
	v := authorevidence.Decide(cands, ev, idx.named, idx.lists)
	p.why = v.Why
	switch {
	case v.Winner != 0:
		p.primary, p.reason = v.Winner, authorIDRepairReasonEvidence
	case credited == 1 && authorevidence.NamesPerson(cands[0].Name):
		p.primary, p.reason = cands[0].ID, authorIDRepairReasonOnly
	case len(cands) == 0 && len(ev.Applied.Authors) == 0 && len(ev.Tags) == 0:
		if a, ok := idx.folderAuthor(b); ok {
			p.primary, p.reason = a.ID, authorIDRepairReasonPath
			p.why = fmt.Sprintf("%s and no artist tag; the book's folder is named %q", ev.Applied.Missing, a.Name)
			return nil
		}
		switch {
		case ev.TagsUnread:
			p.held, p.why = authorIDRepairHeldUndecided, ev.Applied.Missing+"; the tags of its files have not been read"
		case len(ev.TaggedNarrators) > 0:
			p.held, p.why = authorIDRepairHeldUndecided, fmt.Sprintf("%s; the file tags name only %s, the book's narrator", ev.Applied.Missing, strings.Join(ev.TaggedNarrators, ", "))
		default:
			p.primary, p.reason = placeholder, authorIDRepairReasonUnknown
		}
	case len(cands) == 0 && len(ev.Applied.Authors) == 0:
		var named []string
		for _, names := range ev.Tags {
			named = append(named, names...)
		}
		p.held, p.why = authorIDRepairHeldUndecided, fmt.Sprintf("%s; the file tags name %s, who has no author record", ev.Applied.Missing, strings.Join(named, ", "))
	default:
		p.held = authorIDRepairHeldUndecided
	}
	return nil
}

// folderAuthor is the one author the folders above b's own are named for: a
// person with exactly one live record, who does not narrate. Two different
// people are no answer.
func (idx *authorIDIndex) folderAuthor(b *database.Book) (database.Author, bool) {
	narrates := map[string]bool{}
	for _, n := range authorcredit.LooseParts(derefString(b.Narrator)) {
		narrates[util.FoldKey(n)] = true
	}
	var found database.Author
	for _, c := range authorPathLinkCandidates(b.FilePath) {
		k := util.FoldKey(c.Name)
		ids := idx.byName[k]
		if c.IsLeaf || len(ids) != 1 || narrates[k] {
			continue
		}
		a := idx.live[ids[0]]
		if authorcredit.HasSeparator(a.Name) || authorPathLinkNonPersonRow(a.Name) ||
			!authorevidence.NamesPerson(a.Name) || authorevidence.OnlyNarrates(idx.lists, a.Name) {
			continue
		}
		if found.ID != 0 && found.ID != a.ID {
			return database.Author{}, false
		}
		found = a
	}
	return found, found.ID != 0
}

// creditsWith is the credit list to write once the primary is known, and whether
// it differs from joins. The author picked for a dangling id goes first. A
// followed merge or a kept author joins only an empty list: where it belongs in
// a list that names others is the credits backfill's rule.
func (p *authorIDPlan) creditsWith(bookID string, primary int, joins []database.BookAuthor) ([]database.BookAuthor, bool) {
	out := p.credits
	first := func(rows []database.BookAuthor) int {
		for _, ba := range database.NormalizeBookAuthors(slices.Clone(rows), nil) {
			if database.IsAuthorCreditRole(ba.Role) {
				return ba.AuthorID
			}
		}
		return 0
	}
	picked := p.reason != authorIDRepairReasonMerged && p.reason != authorIDRepairReasonCredits
	if head := first(out); head == 0 || (picked && head != primary) {
		out = conflictCredits(bookID, out, primary, 0, false, func(int) bool { return false })
	}
	return out, !undo.SameJunction(out, joins)
}

// authorUserLocked reports a lock the user put on the book's author.
func authorUserLocked(store database.MetadataFieldStateReader, bookID string) (bool, error) {
	locks, err := database.LoadFieldLocks(store, bookID)
	if err != nil {
		return false, fmt.Errorf("read field locks of %s: %w", bookID, err)
	}
	return locks.Locked(database.FieldKeyAuthorName) && !locks.RepairLocked(database.FieldKeyAuthorName), nil
}

// authorIDRepairDangling is phase (a), over bookIDs or, when nil, the whole
// library. It reports whether it wrote anything.
//
// Both passes are bounded pools partitioned BY BOOK: each item is one book, each
// book appears once, and the only rows an item writes are its own book's, so no
// two workers can touch the same row.
func authorIDRepairDangling(
	ctx context.Context,
	env authorIDRepairEnv,
	opID string,
	bookIDs []string,
	lists authority.Lookup,
	lost func() bool,
	res *authorIDRepairResult,
) (bool, error) {
	// unseen is the requested books not yet found to need a repair.
	unseen := make(map[string]bool, len(bookIDs))
	for _, id := range bookIDs {
		unseen[id] = true
	}
	store, dryRun := env.Store, !env.Live
	idx, err := newAuthorIDIndex(store, lists)
	if err != nil {
		return false, err
	}

	// Discovery reads the fail-closed complete list; every candidate is re-read
	// from Pebble before anything is written, so a stale list cannot cause a
	// wrong write, only a missed one the next run finds.
	var books []database.BookCore
	for offset := 0; ; offset += authorIDRepairPageSize {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		page, pErr := store.GetAllBooksCoreComplete(authorIDRepairPageSize, offset)
		if pErr != nil {
			return false, fmt.Errorf("author-id-repair: list books at offset %d: %w", offset, pErr)
		}
		for _, b := range page {
			if bookIDs != nil && !unseen[b.ID] {
				continue
			}
			res.BooksScanned++
			if b.AuthorID == nil {
				res.NilScalarBooks++
				continue
			}
			books = append(books, b)
		}
		env.Progress(res.BooksScanned, 0, fmt.Sprintf("Phase (a): listed %d books", res.BooksScanned))
		if len(page) < authorIDRepairPageSize {
			break
		}
	}
	isLive := func(id int) bool { _, ok := idx.live[id]; return ok }
	affected := make([]bool, len(books)) // each worker writes only its own index
	if err := env.Items(ctx, len(books), t6g1ItemsOptions{
		Concurrency: runtime.NumCPU(),
		Label:       func(i, total int) string { return fmt.Sprintf("Phase (a): reading credits %d/%d", i+1, total) },
	}, func(_ context.Context, i int) error {
		if !isLive(*books[i].AuthorID) {
			affected[i] = true
			return nil
		}
		joins, jErr := store.GetBookAuthors(books[i].ID)
		if jErr != nil {
			return fmt.Errorf("author-id-repair: read credits of %s: %w", books[i].ID, jErr)
		}
		affected[i] = slices.ContainsFunc(joins, func(ba database.BookAuthor) bool { return !isLive(ba.AuthorID) })
		return nil
	}); err != nil {
		return false, err
	}
	var candidates []database.BookCore
	ids := map[int]struct{}{}
	for i, b := range books {
		if !affected[i] {
			continue
		}
		candidates = append(candidates, b)
		delete(unseen, b.ID)
		if !isLive(*b.AuthorID) {
			ids[*b.AuthorID] = struct{}{}
		}
	}
	res.BookIDsUnaffected = slices.Sorted(maps.Keys(unseen))
	res.DanglingBooks, res.DanglingAuthorIDs = len(candidates), len(ids)
	if len(candidates) == 0 {
		return false, nil
	}

	unknown := &unknownAuthorRow{env: env}
	if u, uErr := store.GetAuthorByName(database.UnknownAuthorName); uErr != nil {
		return false, fmt.Errorf("author-id-repair: resolve %q: %w", database.UnknownAuthorName, uErr)
	} else if u != nil {
		unknown.id = u.ID
	}

	var mu sync.Mutex
	done, anyWrite := 0, false
	record := func(ch authorIDScalarChange, outcome string) {
		mu.Lock()
		defer mu.Unlock()
		done++
		res.DanglingOutcomes[outcome]++
		if ch.BookID != "" {
			res.DanglingChanges = append(res.DanglingChanges, ch)
		}
		if ch.Applied {
			anyWrite = true
			res.UndoLedgerRows++
		}
	}
	runErr := env.Items(ctx, len(candidates), t6g1ItemsOptions{
		Concurrency: runtime.NumCPU(),
		// Label runs inside each worker goroutine, so it reads done under mu.
		Label: func(i, total int) string {
			mu.Lock()
			d := done
			mu.Unlock()
			return fmt.Sprintf("Phase (a): missing author ids %d/%d (processed %d)", i+1, total, d)
		},
	}, func(ctx context.Context, i int) error {
		c := candidates[i]
		if !dryRun {
			// The book is held (internal/booklock) from before the re-read until its
			// write has landed, so the scan and other writers of this book wait for
			// it and nothing else waits for the run.
			release, lerr := booklock.Hold(ctx, c.ID)
			if lerr != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				record(authorIDScalarChange{BookID: c.ID, OldAuthorID: *c.AuthorID, Error: "lock the book: " + lerr.Error()}, "failed")
				return nil
			}
			defer release()
			if lost() {
				return fmt.Errorf("author-id-repair: scan stand-down lease lost; refusing to keep writing")
			}
		}
		record(authorIDRepairBook(env, idx, unknown, opID, c))
		return nil
	})
	sort.Slice(res.DanglingChanges, func(i, j int) bool { return res.DanglingChanges[i].BookID < res.DanglingChanges[j].BookID })
	res.UnknownAuthorID = unknown.id
	return anyWrite, runErr
}

// unknownAuthorRow is the placeholder record, created at most once and only by an
// apply that needs it.
type unknownAuthorRow struct {
	env authorIDRepairEnv
	mu  sync.Mutex
	id  int
}

// get answers 0 in a dry run whose row does not exist yet.
func (u *unknownAuthorRow) get() (int, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.id != 0 || !u.env.Live {
		return u.id, nil
	}
	a, err := u.env.Writer.CreateAuthor(database.UnknownAuthorName)
	if err != nil || a == nil || a.ID <= 0 {
		return 0, fmt.Errorf("create %q: %v", database.UnknownAuthorName, err)
	}
	u.id = a.ID
	return u.id, nil
}

// authorIDRepairBook plans and, in an apply, writes one book. It returns the
// change to report (no BookID: report only the count) and its outcome.
func authorIDRepairBook(env authorIDRepairEnv, idx *authorIDIndex, unknown *unknownAuthorRow, opID string, c database.BookCore) (authorIDScalarChange, string) {
	store := env.Store
	ch := authorIDScalarChange{BookID: c.ID, OldAuthorID: *c.AuthorID}
	fail := func(outcome, format string, args ...any) (authorIDScalarChange, string) {
		ch.Error = fmt.Sprintf(format, args...)
		return ch, outcome
	}
	// Pebble re-read: the row decides, not the projection.
	full, err := store.GetBookByID(c.ID)
	if err != nil {
		return fail("failed_read", "%v", err)
	}
	if full == nil || full.AuthorID == nil || *full.AuthorID != ch.OldAuthorID {
		return authorIDScalarChange{}, "changed_since_scan"
	}
	joins, err := store.GetBookAuthors(c.ID)
	if err != nil {
		return fail("failed_read", "%v", err)
	}
	p, err := planAuthorIDs(store, idx, full, joins)
	if err != nil {
		return fail("failed_read", "%v", err)
	}
	if p == nil {
		return authorIDScalarChange{}, "resolves_on_reread"
	}
	if p.held == "" {
		held, why, err := applygate.BookManualOnly(env.ManualOnly, full)
		if err != nil {
			return fail("failed_read", "owner-manual check: %v", err)
		}
		if held {
			p.held, p.reason, p.why = authorIDRepairHeldOwnerManual, "", why
		}
	}
	ch.Reason, ch.Why = p.reason, p.why
	if p.held != "" {
		return ch, p.held
	}
	if p.primary == 0 {
		if p.primary, err = unknown.get(); err != nil {
			return fail("failed", "%v", err)
		}
		ch.WouldCreateUnknown = p.primary == 0
	}
	ch.NewAuthorID = p.primary
	credits, creditsChanged := p.creditsWith(c.ID, p.primary, joins)
	ch.CreditsChanged = creditsChanged
	outcome, would := "repointed", "would_repoint"
	if p.reason == authorIDRepairReasonCredits {
		outcome, would = authorIDRepairCreditsRepaired, "would_repair_credits"
	}
	if !env.Live {
		return ch, would
	}
	target, err := idx.resolve(p.primary)
	if err != nil || target == nil || target.ID != p.primary {
		return fail("failed", "author %d did not resolve: %v", p.primary, err)
	}
	written, err := authorIDRepairWrite(env, opID, full, joins, target, credits, creditsChanged)
	if err != nil {
		return fail("failed", "%v", err)
	}
	if !written {
		return authorIDScalarChange{}, "changed_since_scan"
	}
	ch.Applied = true
	return ch, outcome
}

// authorIDRepairWrite journals the change and then writes it, only while the book
// still holds what was read. The row is recorded first: a row that cannot be
// recorded means no write, and a write that does not land voids its row. It
// reports false when the book changed meanwhile.
//
// AuthorID alone is an author_id_repoint row and a ModifyBook. With the credit
// list it is a junk_author_credits row and one commit of both
// (ModifyBookCredits), so no reader sees one without the other.
func authorIDRepairWrite(env authorIDRepairEnv, opID string, full *database.Book, joins []database.BookAuthor,
	target *database.Author, credits []database.BookAuthor, creditsChanged bool) (bool, error) {
	old, snapshot := *full.AuthorID, full.Author
	var row *database.OperationChange
	if creditsChanged {
		ov, nv, err := authorFieldsUndo(full.AuthorID, snapshot, joins, target.ID, credits)
		if err != nil {
			return false, fmt.Errorf("undo row not built: %w", err)
		}
		row = &database.OperationChange{BookID: full.ID, ChangeType: undo.ChangeTypeJunkAuthorCredits,
			FieldName: "book_authors", OldValue: ov, NewValue: nv}
	} else {
		var err error
		if row, err = undo.NewAuthorIDRepointRow(full.ID, old, snapshot, target.ID); err != nil {
			return false, fmt.Errorf("undo row not built: %w", err)
		}
	}
	void, err := env.Writer.JournalStep(opID, row)
	if err != nil {
		return false, fmt.Errorf("undo row not recorded: %w", err)
	}
	wrote := false
	apply := func(cur *database.Book) error {
		if cur.AuthorID == nil || *cur.AuthorID != old || !sameAuthorObject(cur.Author, snapshot) {
			return database.ErrSkipBookWrite
		}
		if locked, lerr := authorUserLocked(env.Store, cur.ID); lerr != nil {
			return lerr
		} else if locked {
			return database.ErrSkipBookWrite
		}
		cur.AuthorID, cur.Author = &target.ID, target
		wrote = true
		return nil
	}
	var after *database.Book
	if creditsChanged {
		after, _, err = env.Writer.ModifyBookCredits(full.ID, func(cur *database.Book, edit *database.BookCreditsEdit) error {
			if !undo.SameJunction(edit.Authors, joins) {
				return database.ErrSkipBookWrite
			}
			if err := apply(cur); err != nil {
				return err
			}
			edit.Authors = slices.Clone(credits)
			return nil
		})
	} else {
		after, err = env.Writer.ModifyBook(full.ID, apply)
	}
	if err == nil && after == nil {
		err = errors.New("book vanished before the write")
	}
	if err != nil || !wrote {
		if verr := void(); verr != nil {
			env.Logger.Warn("author-id-repair: could not void the undo row of a write that did not land",
				"book_id", full.ID, "err", verr)
		}
		return false, err
	}
	return true, nil
}
