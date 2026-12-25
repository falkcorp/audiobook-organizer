// file: internal/plugins/maintenance/junk_author_given.go
// guid: 4e2cd772-1bcb-43d8-bc90-2a17b281f2ec

package maintenance

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/authorjunk"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

// junkAuthorSrcGiven: a person named the author.
const junkAuthorSrcGiven = "given"

// junkAuthorSkipAuthorMoved: the book is not credited to the author the person saw.
const junkAuthorSkipAuthorMoved = "skipped_author_changed"

// junkAuthorSkipSameAuthors: the book already has exactly the given list.
const junkAuthorSkipSameAuthors = "skipped_same_authors"

// givenAuthor is one author change a person chose: the book is credited to From
// (usually its reader, or a publisher) and To, an existing author, wrote it.
// The rules that guess whether From is a person and who the author is do not
// run. A book no longer credited to From is skipped. SoleAuthor also removes the
// book's other author credits ("Book 1 (Unabridged)" beside the real one);
// without it they stay, as real co-authors must.
//
// Authors, given in place of To, is the book's whole author credit in order:
// the first becomes the main author and every other author credit goes (a
// combined "A, B" beside A, a wrong main author beside the right credits).
// Reader credits stay. CreateMissing, with Authors only, lets a name without a
// record get one; without it a misspelt name is held, never created. From may
// be left out with Authors: the row is for a book that has no author. From may
// also be one of several Authors: that author is right and stays, and the list
// adds the co-authors the book lacks or puts them in order. A book that already
// has exactly the list is skipped.
//
// Confirmed says the wanted names are authors although a book or series is
// called the same ("Shirtaloon"). They must have a record already.
type givenAuthor struct {
	BookID        string   `json:"book_id"`
	From          string   `json:"from,omitempty"`
	To            string   `json:"to,omitempty"`
	SoleAuthor    bool     `json:"sole_author,omitempty"`
	Authors       []string `json:"authors,omitempty"`
	CreateMissing bool     `json:"create_missing,omitempty"`
	Confirmed     bool     `json:"confirmed,omitempty"`
}

var _ repairs.ITunesDatabaseOnlyRow = (*junkAuthorFixer)(nil)

// ITunesDatabaseOnlyRow: a book a person listed is credited in the database
// although it has a file under books/itunes, as the junk-title fixer does. The
// apply writes credits, the main author, their lock and maybe an author record:
// no file, no tag, no iTunes id. The source is written by junkAuthorRow and
// read back from the plan, which no caller can write.
func (f *junkAuthorFixer) ITunesDatabaseOnlyRow(row repairs.Row) bool {
	return row.Proposed["source"] == junkAuthorSrcGiven
}

// checkGivenAuthors trims the list and refuses one that is incomplete, repeats
// a book or changes nothing.
func checkGivenAuthors(given []givenAuthor) error {
	seen := map[string]bool{}
	for i := range given {
		g := &given[i]
		g.BookID, g.From, g.To = strings.TrimSpace(g.BookID), strings.TrimSpace(g.From), strings.TrimSpace(g.To)
		switch {
		case g.BookID == "" || (g.To == "" && len(g.Authors) == 0) || (g.From == "" && len(g.Authors) == 0):
			return fmt.Errorf("%s: books[%d] needs book_id, from and to (or authors)", junkAuthorFixerID, i)
		case len(g.Authors) > 0 && (g.To != "" || g.SoleAuthor):
			return fmt.Errorf("%s: book %s: authors is the whole list; to and sole_author do not go with it", junkAuthorFixerID, g.BookID)
		case len(g.Authors) == 0 && g.CreateMissing:
			return fmt.Errorf("%s: book %s: create_missing needs authors", junkAuthorFixerID, g.BookID)
		case seen[g.BookID]:
			return fmt.Errorf("%s: book %s is listed twice", junkAuthorFixerID, g.BookID)
		case g.To != "" && g.From == g.To:
			return fmt.Errorf("%s: book %s already names %q", junkAuthorFixerID, g.BookID, g.To)
		}
		seen[g.BookID] = true
		for j, name := range g.Authors {
			name = strings.TrimSpace(name)
			if name == "" || (name == g.From && len(g.Authors) == 1) || slices.Contains(g.Authors[:j], name) {
				return fmt.Errorf("%s: book %s: authors[%d] %q is empty, listed twice or the only author and already named", junkAuthorFixerID, g.BookID, j, name)
			}
			g.Authors[j] = name
		}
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
	wanted := g.Authors
	if len(wanted) == 0 {
		wanted = []string{g.To}
	}
	to := strings.Join(wanted, "; ")
	d := &junkAuthorBookDecision{Book: database.BookCore{ID: g.BookID}, Author: database.Author{Name: g.From},
		Decision: junkAuthorDecRelink, Source: junkAuthorSrcGiven, SoleAuthor: g.SoleAuthor,
		Confirmed: g.Confirmed, KeepsAuthor: g.From != "" && slices.Contains(g.Authors, g.From)}
	row := func(skip, why string) (repairs.Row, error) {
		d.Skip, d.SkipReason = skip, why
		r := junkAuthorRow(d)
		r.RowID = g.BookID
		r.Reason = fmt.Sprintf("author given by a person: %q, not %q", to, g.From)
		if g.From == "" {
			r.Reason = fmt.Sprintf("author given by a person: %q; the book has none", to)
		}
		if d.KeepsAuthor {
			r.Reason = fmt.Sprintf("author list given by a person: %q; %q stays", to, g.From)
		}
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
		case !slices.Contains(wanted, a.Name):
			others = append(others, a.Name)
		}
	}
	switch {
	case g.From == "" && len(ids) > 0:
		return row(junkAuthorSkipAuthorMoved, "the book has an author now")
	case g.From != "" && !found:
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

	var creates []string
	targets := make([]database.Author, 0, len(wanted))
	for _, name := range wanted {
		t, why := idx.givenTarget(name, g, b)
		if why != "" {
			return row(junkAuthorSkipAmbiguous, why)
		}
		if t.ID == 0 {
			creates = append(creates, name)
		}
		if name == g.From {
			t = d.Author // the record the book has, should two share the name
		}
		targets = append(targets, t)
	}
	d.Target = targets[0]
	if len(g.Authors) > 0 {
		d.Targets = targets
		if len(creates) == 0 && b.AuthorID != nil && *b.AuthorID == targets[0].ID &&
			sameCreditList(d.Credits, replaceAuthors(d.Credits, b.ID, targets)) {
			return row(junkAuthorSkipSameAuthors, "the book already has exactly these authors")
		}
	}
	r, err := row("", "")
	if len(g.Authors) > 0 {
		r.Proposed["author"] = to
		delete(r.Proposed, "author_id")
		if len(creates) > 0 {
			r.Proposed["creates"] = strings.Join(creates, "; ")
		}
		r.Fingerprint = givenListFingerprint(d, wanted)
	}
	if len(others) > 0 {
		r.Current["other_authors"] = strings.Join(others, "; ")
		if g.SoleAuthor || len(g.Authors) > 0 {
			r.Reason += "; also removes " + r.Current["other_authors"]
		}
	}
	return r, err
}

// givenTarget finds the one author record a given name means, or says why the
// name cannot be used. Of several records with the name, the only one with books
// is meant. With CreateMissing, a name no record is spelled like comes back
// with ID 0: Apply makes the record.
func (idx *junkAuthorIndex) givenTarget(name string, g givenAuthor, b *database.Book) (database.Author, string) {
	var found []database.Author
	for _, a := range idx.authorsByID {
		if a.Name == name {
			found = append(found, a)
		}
	}
	if len(found) > 1 {
		if used := slices.DeleteFunc(slices.Clone(found), func(a database.Author) bool { return len(idx.ownBooks[a.ID]) == 0 }); len(used) == 1 {
			found = used
		}
	}
	t := database.Author{Name: name}
	switch {
	case len(found) == 1:
		t = found[0]
	case len(found) > 1 || !g.CreateMissing:
		return t, fmt.Sprintf("%d author records are named %q; it takes exactly one", len(found), name)
	default:
		if like := idx.byName[authorjunk.FoldKey(name)]; len(like) > 0 {
			return t, fmt.Sprintf("%q is spelled like the existing author %q", name, like[0].Name)
		}
		if !idx.mintable(name) {
			return t, fmt.Sprintf("%q is not a name to create an author for", name)
		}
	}
	if g.Confirmed && t.ID > 0 {
		return t, ""
	}
	if v := idx.classifyName(name); v.Junk() {
		return t, fmt.Sprintf("%q is not a person (%s)", name, v.Rule)
	}
	if code, why := idx.workTarget(name, t.ID, b.Title, b.SeriesID); code != "" {
		return t, fmt.Sprintf("%q is %s", name, why)
	}
	return t, ""
}

// givenListFingerprint covers what a list row was decided on: the wanted
// names, the credits, the main author and the wrong name. Not the wanted
// authors' ids: a record made by an earlier row of the same run is the one
// this row asked for.
func givenListFingerprint(d *junkAuthorBookDecision, wanted []string) string {
	parts := []string{"given-list", strconv.Itoa(d.Author.ID), intPtrString(d.Primary)}
	for _, ba := range d.Credits {
		parts = append(parts, fmt.Sprintf("%d:%s", ba.AuthorID, ba.Role))
	}
	return fingerprintStrings(append(append(parts, "to"), wanted...)...)
}

// replaceAuthors makes authors the book's author credits, in order, ahead of
// its other credits (readers), which stay as they are.
func replaceAuthors(cur []database.BookAuthor, bookID string, authors []database.Author) []database.BookAuthor {
	out := make([]database.BookAuthor, 0, len(cur)+len(authors))
	for i, a := range authors {
		role := "author"
		if i > 0 {
			role = "co-author"
		}
		out = append(out, database.BookAuthor{BookID: bookID, AuthorID: a.ID, Role: role})
	}
	for _, ba := range cur {
		if !isPrimaryAuthorRole(ba.Role) {
			out = append(out, ba)
		}
	}
	for i := range out {
		out[i].Position = i
	}
	return out
}
