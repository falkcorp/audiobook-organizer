// file: internal/plugins/maintenance/junk_title_given.go
// guid: 20b0a909-0d2a-420a-98f9-1f247379499d

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

// junkTitleParams are the fixer's optional plan params. With none it plans the
// whole library from evidence. With titles it plans exactly those books and
// proposes exactly those titles: a person has read the list, so the rules that
// guess whether a book is whole and what it is called do not run.
type junkTitleParams struct {
	Titles []givenTitle `json:"titles,omitempty"`
}

// givenTitle is one retitle a person chose. From is the stored title they saw:
// a book that holds another one by now is skipped.
type givenTitle struct {
	BookID string `json:"book_id"`
	From   string `json:"from"`
	To     string `json:"to"`
}

// parseJunkTitleParams returns the given titles in list order, nil when the
// params name none.
func parseJunkTitleParams(raw json.RawMessage) ([]givenTitle, error) {
	if s := strings.TrimSpace(string(raw)); s == "" || s == "null" {
		return nil, nil
	}
	var p junkTitleParams
	if err := decodeStrictParams(raw, &p); err != nil {
		return nil, fmt.Errorf("%s: %w", junkTitlesFixerID, err)
	}
	seen := map[string]bool{}
	for i := range p.Titles {
		g := &p.Titles[i]
		g.BookID, g.To = strings.TrimSpace(g.BookID), strings.TrimSpace(g.To)
		switch {
		case g.BookID == "" || g.From == "" || g.To == "":
			return nil, fmt.Errorf("%s: titles[%d] needs book_id, from and to", junkTitlesFixerID, i)
		case seen[g.BookID]:
			return nil, fmt.Errorf("%s: book %s is listed twice", junkTitlesFixerID, g.BookID)
		case g.From == g.To:
			return nil, fmt.Errorf("%s: book %s already has the title %q", junkTitlesFixerID, g.BookID, g.To)
		case metadata.ClassifyJunkTitle(g.To) != metadata.JunkNone:
			return nil, fmt.Errorf("%s: %q, given for book %s, is not a title", junkTitlesFixerID, g.To, g.BookID)
		}
		seen[g.BookID] = true
	}
	return p.Titles, nil
}

// planGiven builds one row per given title, in list order. A list is what a
// person can read, so the reads are a plain loop.
func (f *junkTitleFixer) planGiven(ctx context.Context, given []givenTitle) ([]repairs.Row, error) {
	st := f.p.fixerStores(ctx)
	rows := make([]repairs.Row, 0, len(given))
	for _, g := range given {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		r, err := f.evaluateGiven(st, g)
		if err != nil {
			r = repairs.Row{RowID: g.BookID, BookIDs: []string{g.BookID}, Title: g.From,
				Skipped: "error", SkipReason: err.Error(), Reason: err.Error(), Risk: repairs.RiskReview}
			r.Fingerprint = junkFingerprint(r, "")
		}
		rows = append(rows, r)
	}
	return rows, nil
}

// evaluateGiven decides one given title. It keeps every rule that protects the
// book as it is now: the book must be live and still hold the title the person
// saw, and a locked title is never rewritten. The framework's own guards
// (iTunes, Doctor Who / Big Finish / Torchwood) run on the row as on any other.
func (f *junkTitleFixer) evaluateGiven(st FixerStores, g givenTitle) (repairs.Row, error) {
	store := st.OpsStore()
	if store == nil {
		return repairs.Row{}, fmt.Errorf("database not initialized")
	}
	r := repairs.Row{RowID: g.BookID, BookIDs: []string{g.BookID}, Title: g.From, Risk: repairs.RiskLow}
	skip := func(kind, why string) (repairs.Row, error) {
		r.Skipped, r.SkipReason, r.Reason, r.Risk = kind, why, why, repairs.RiskReview
		r.Fingerprint = junkFingerprint(r, why)
		return r, nil
	}
	b, err := store.GetBookByID(g.BookID)
	if err != nil {
		return repairs.Row{}, fmt.Errorf("read book %s: %w", g.BookID, err)
	}
	if b == nil || b.IsSoftDeleted() {
		return skip(junkSkipGone, "the book no longer exists")
	}
	r.Title, r.Current = b.Title, map[string]string{"title": b.Title}
	if b.AuthorID != nil {
		a, aerr := store.GetAuthorByID(*b.AuthorID)
		if aerr != nil {
			return repairs.Row{}, fmt.Errorf("read the author of %s: %w", g.BookID, aerr)
		}
		if a != nil {
			r.Author = a.Name
		}
	}
	if b.Title != g.From {
		return skip(junkSkipTitleMoved, fmt.Sprintf("the title is now %q, not %q", b.Title, g.From))
	}
	states, err := store.GetMetadataFieldStates(b.ID)
	if err != nil {
		return repairs.Row{}, fmt.Errorf("read field states of %s: %w", b.ID, err)
	}
	for i := range states {
		if states[i].Field == database.FieldKeyTitle && states[i].HasUserOverride() {
			return skip(lockHold(&states[i], "title"))
		}
	}
	if why := legacyStateUnreadable(store, b.ID, states); why != "" {
		return skip(junkSkipNeedsManual, why)
	}
	locked, err := database.LockedUserFields(store, b.ID)
	if err != nil {
		return repairs.Row{}, fmt.Errorf("read field locks of %s: %w", b.ID, err)
	}
	if locked[database.FieldKeyTitle] {
		return skip(junkSkipUserLocked, "the title carries a user override; it is never rewritten")
	}
	r.Proposed = map[string]string{"title": g.To}
	r.Reason = "title given by a person"
	r.Detail = &junkDecision{bookID: b.ID, oldTitle: b.Title, newTitle: g.To}
	r.Fingerprint = junkFingerprint(r, "given")
	return r, nil
}
