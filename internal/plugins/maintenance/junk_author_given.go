// file: internal/plugins/maintenance/junk_author_given.go
// guid: 4e2cd772-1bcb-43d8-bc90-2a17b281f2ec

package maintenance

import (
	"context"
	"fmt"
	"slices"
	"strings"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

// junkAuthorSrcGiven: a person named the author.
const junkAuthorSrcGiven = "given"

// junkAuthorSkipAuthorMoved: the book is not credited to the author the person saw.
const junkAuthorSkipAuthorMoved = "skipped_author_changed"

// givenAuthor is one author change a person chose: the book is credited to From
// (usually its reader, or a publisher) and To, an existing author, wrote it.
// The rules that guess whether From is a person and who the author is do not
// run. A book no longer credited to From is skipped. SoleAuthor also removes the
// book's other author credits ("Book 1 (Unabridged)" beside the real one);
// without it they stay, as real co-authors must.
type givenAuthor struct {
	BookID     string `json:"book_id"`
	From       string `json:"from"`
	To         string `json:"to"`
	SoleAuthor bool   `json:"sole_author,omitempty"`
}

// checkGivenAuthors trims the list and refuses one that is incomplete, repeats
// a book or changes nothing.
func checkGivenAuthors(given []givenAuthor) error {
	seen := map[string]bool{}
	for i := range given {
		g := &given[i]
		g.BookID, g.From, g.To = strings.TrimSpace(g.BookID), strings.TrimSpace(g.From), strings.TrimSpace(g.To)
		switch {
		case g.BookID == "" || g.From == "" || g.To == "":
			return fmt.Errorf("%s: books[%d] needs book_id, from and to", junkAuthorFixerID, i)
		case seen[g.BookID]:
			return fmt.Errorf("%s: book %s is listed twice", junkAuthorFixerID, g.BookID)
		case g.From == g.To:
			return fmt.Errorf("%s: book %s already names %q", junkAuthorFixerID, g.BookID, g.To)
		}
		seen[g.BookID] = true
	}
	return nil
}

// planGiven builds one row per given book, in list order. A list is what a
// person can read, so the reads are a plain loop.
func (f *junkAuthorFixer) planGiven(ctx context.Context, store OpsStore, idx *junkAuthorIndex, given []givenAuthor) ([]repairs.Row, error) {
	rows := make([]repairs.Row, 0, len(given))
	for _, g := range given {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		r, err := evaluateGivenAuthor(store, idx, g)
		if err != nil {
			r = repairs.Row{RowID: g.BookID, BookIDs: []string{g.BookID}, Author: g.From, Risk: repairs.RiskReview,
				Skipped: repairs.SkipGuardUnreadable, SkipReason: err.Error(), Reason: err.Error(),
				Fingerprint: fingerprintStrings("err", g.BookID)}
		}
		r.Detail = nil
		rows = append(rows, r)
	}
	return rows, nil
}

// evaluateGivenAuthor decides one given book. The row id is the book id. The
// decision goes through the fixer's own Apply, so the checks Apply makes on the
// target (not junk, not a work in this library) are made here too: a plan never
// shows a row that Apply would refuse.
func evaluateGivenAuthor(store OpsStore, idx *junkAuthorIndex, g givenAuthor) (repairs.Row, error) {
	d := &junkAuthorBookDecision{Book: database.BookCore{ID: g.BookID}, Author: database.Author{Name: g.From},
		Decision: junkAuthorDecRelink, Source: junkAuthorSrcGiven, SoleAuthor: g.SoleAuthor}
	row := func(skip, why string) (repairs.Row, error) {
		d.Skip, d.SkipReason = skip, why
		r := junkAuthorRow(d)
		r.RowID = g.BookID
		r.Reason = fmt.Sprintf("author given by a person: %q, not %q", g.To, g.From)
		for _, k := range []string{"class", "rule", "strength"} {
			delete(r.Current, k)
		}
		if skip == "" {
			r.Risk = repairs.RiskLow
		}
		return r, nil
	}
	b, err := store.GetBookByID(g.BookID)
	if err != nil {
		return repairs.Row{}, fmt.Errorf("read book %s: %w", g.BookID, err)
	}
	if b == nil || b.IsSoftDeleted() {
		return row(junkSkipGone, "the book no longer exists")
	}
	d.Book, d.Primary = bookCoreOf(b), b.AuthorID
	if d.Credits, err = store.GetBookAuthors(b.ID); err != nil {
		return repairs.Row{}, fmt.Errorf("read the credits of %s: %w", b.ID, err)
	}

	// From: the primary, or a credit in an author role. A reader's own credit
	// is right as it is.
	ids := []int{}
	if b.AuthorID != nil {
		ids = append(ids, *b.AuthorID)
	}
	for _, ba := range d.Credits {
		if isPrimaryAuthorRole(ba.Role) {
			ids = append(ids, ba.AuthorID)
		}
	}
	found := false
	var others []string
	for i, id := range ids {
		if slices.Contains(ids[:i], id) {
			continue
		}
		a, aerr := store.GetAuthorByID(id)
		if aerr != nil {
			return repairs.Row{}, fmt.Errorf("read author %d: %w", id, aerr)
		}
		switch {
		case a == nil || a.ID != id:
			others = append(others, fmt.Sprintf("author %d", id))
		case a.Name == g.From && !found:
			d.Author, found = *a, true
		case a.Name != g.To:
			others = append(others, a.Name)
		}
	}
	if !found {
		return row(junkAuthorSkipAuthorMoved, fmt.Sprintf("the book is no longer credited to %q", g.From))
	}

	if g.SoleAuthor && (b.AuthorID == nil || *b.AuthorID != d.Author.ID) {
		return row(junkAuthorSkipAmbiguous, fmt.Sprintf("%q is not the book's main author, so its other authors cannot be removed with it", g.From))
	}

	locks, err := database.LoadFieldLocks(store, b.ID)
	if err != nil {
		return repairs.Row{}, fmt.Errorf("read field locks of %s: %w", b.ID, err)
	}
	if d.AuthorLocked = locks.Locked(database.FieldKeyAuthorName); d.AuthorLocked {
		return row(junkAuthorSkipUserLocked, "the author is locked; it is never rewritten")
	}

	var targets []database.Author
	for _, a := range idx.authorsByID {
		if a.Name == g.To {
			targets = append(targets, a)
		}
	}
	if len(targets) != 1 {
		return row(junkAuthorSkipAmbiguous, fmt.Sprintf("%d author records are named %q; it takes exactly one", len(targets), g.To))
	}
	d.Target = targets[0]
	if v := idx.classifyName(d.Target.Name); v.Junk() {
		return row(junkAuthorSkipAmbiguous, fmt.Sprintf("%q is not a person (%s)", g.To, v.Rule))
	}
	if code, why := idx.workTarget(d.Target.Name, d.Target.ID, b.Title, b.SeriesID); code != "" {
		return row(junkAuthorSkipAmbiguous, fmt.Sprintf("%q is %s", g.To, why))
	}
	r, err := row("", "")
	if len(others) > 0 {
		r.Current["other_authors"] = strings.Join(others, "; ")
		if g.SoleAuthor {
			r.Reason += "; also removes " + r.Current["other_authors"]
		}
	}
	return r, err
}
