// file: internal/plugins/maintenance/junk_title_given.go
// guid: 20b0a909-0d2a-420a-98f9-1f247379499d

package maintenance

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

// junkTitleParams are the fixer's optional plan params. With none it plans the
// whole library from evidence. With titles it plans exactly those books and
// proposes exactly those titles: a person has read the list, so the rules that
// guess whether a book is whole and what it is called do not run.
//
// With chapters it plans exactly those books and gives their files the names
// listed (junk_title_chapters.go). With details it changes or empties the fields
// listed (junk_title_details.go). The three do not go together.
type junkTitleParams struct {
	Titles   []givenTitle        `json:"titles,omitempty"`
	Chapters []givenChapterNames `json:"chapters,omitempty"`
	Details  []givenDetails      `json:"details,omitempty"`
}

// givenTitle is one retitle a person chose. From is the stored title they saw:
// a book that holds another one by now is skipped. Series and Position, given
// together, move a number out of the title into the series position.
// NumberTitle says that To is a bare number on purpose (Peter Clines's "14"),
// which is a chapter title otherwise. RepairLock is the id of the earlier Repairs
// operation whose lock holds the title now: the lock is there to stop machines, and
// naming the operation says the person knows which repair they correct. No other
// lock is replaced, a person's least of all.
type givenTitle struct {
	BookID      string `json:"book_id"`
	From        string `json:"from"`
	To          string `json:"to"`
	Series      string `json:"series,omitempty"`
	Position    int    `json:"position,omitempty"`
	NumberTitle bool   `json:"number_title,omitempty"`
	RepairLock  string `json:"repair_lock,omitempty"`
}

// ownerApprovedTitleLists are the checksums (givenListSum) of the lists the
// owner read and approved for Doctor Who / Big Finish / Torchwood books. Only a
// plan of exactly such a list gets past that guard (repairs.OwnerListed).
var ownerApprovedTitleLists = map[string]string{
	"cd22d2853cbcb24aa20ca5ff56ed3ebfff975f6d212ae34b6210f1d5e8aef318": "2026-12-22, 90 Big Finish titles: the number moves to the series position",
}

// givenListSum identifies a list by its whole content: the sha256 of its
// titles in book id order, fields tab-separated, one title a line. A repair lock
// to replace adds a field, so a list without one keeps the sum it was approved by.
func givenListSum(given []givenTitle) string {
	lines := make([]string, len(given))
	for i, g := range given {
		fields := []string{g.BookID, g.From, g.To, g.Series, strconv.Itoa(g.Position)}
		if g.RepairLock != "" {
			fields = append(fields, g.RepairLock)
		}
		lines[i] = strings.Join(fields, "\t")
	}
	slices.Sort(lines)
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:])
}

// givenState is stored with a planned row of an owner-approved list.
type givenState struct {
	OwnerList string `json:"owner_list"`
}

var _ repairs.OwnerListed = (*junkTitleFixer)(nil)

// OwnerListed implements repairs.OwnerListed. The state is written by
// evaluateGiven only for a list whose checksum is approved, and is read back
// from the stored plan, which no caller can write.
func (f *junkTitleFixer) OwnerListed(row repairs.Row) bool {
	var st givenState
	if len(row.State) == 0 || json.Unmarshal(row.State, &st) != nil {
		return false
	}
	_, ok := ownerApprovedTitleLists[st.OwnerList]
	return ok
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
		g.BookID, g.To, g.Series = strings.TrimSpace(g.BookID), strings.TrimSpace(g.To), strings.TrimSpace(g.Series)
		g.RepairLock = strings.TrimSpace(g.RepairLock)
		switch {
		case g.BookID == "" || g.From == "" || g.To == "":
			return nil, fmt.Errorf("%s: titles[%d] needs book_id, from and to", junkTitlesFixerID, i)
		case seen[g.BookID]:
			return nil, fmt.Errorf("%s: book %s is listed twice", junkTitlesFixerID, g.BookID)
		case g.From == g.To:
			return nil, fmt.Errorf("%s: book %s already has the title %q", junkTitlesFixerID, g.BookID, g.To)
		case (g.Series == "") != (g.Position == 0) || g.Position < 0:
			return nil, fmt.Errorf("%s: book %s needs both a series and a position above 0, or neither", junkTitlesFixerID, g.BookID)
		case database.IsRepairLockSource(g.RepairLock):
			return nil, fmt.Errorf("%s: book %s: repair_lock is the operation's id alone, not %q", junkTitlesFixerID, g.BookID, g.RepairLock)
		case g.NumberTitle && strings.Trim(g.To, "0123456789") != "":
			return nil, fmt.Errorf("%s: %q, given for book %s as a number title, is not a number", junkTitlesFixerID, g.To, g.BookID)
		case !g.NumberTitle && metadata.ClassifyJunkTitle(g.To) != metadata.JunkNone:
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
	sum := givenListSum(given)
	for _, g := range given {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		r, err := f.evaluateGiven(st, g, sum)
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
// saw, and a locked title is never rewritten, except over the lock of the one
// earlier repair the list names (givenTitle.RepairLock). The framework's own guard
// (Doctor Who / Big Finish / Torchwood) runs on the row as on any other, unless
// the whole list is one the owner approved for such books.
func (f *junkTitleFixer) evaluateGiven(st FixerStores, g givenTitle, listSum string) (repairs.Row, error) {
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
		if states[i].Field == database.FieldKeyTitle && states[i].HasUserOverride() && !isLockOfRepair(&states[i], g.RepairLock) {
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
	if held, herr := titleHeld(store, b.ID, g.RepairLock); herr != nil {
		return repairs.Row{}, fmt.Errorf("read field locks of %s: %w", b.ID, herr)
	} else if held {
		return skip(junkSkipUserLocked, "the title carries a user override; it is never rewritten")
	}
	if _, ok := ownerApprovedTitleLists[listSum]; ok {
		if r.State, err = json.Marshal(givenState{OwnerList: listSum}); err != nil {
			return repairs.Row{}, err
		}
	}
	r.Proposed = map[string]string{"title": g.To}
	r.Reason = "title given by a person"
	d := &junkDecision{bookID: b.ID, oldTitle: b.Title, newTitle: g.To, repairLock: g.RepairLock}
	r.Detail = d
	if g.RepairLock != "" {
		r.Reason += "; replaces the title locked by repair " + g.RepairLock
	}
	if g.Series == "" {
		r.Fingerprint = junkFingerprint(r, strings.TrimSpace("given "+g.RepairLock))
		return r, nil
	}
	if locked[database.FieldKeySeriesName] || locked[database.FieldKeySeriesPosition] {
		return skip(junkSkipUserLocked, "the series or its position is locked; it is never rewritten")
	}
	all, err := store.GetAllSeries()
	if err != nil {
		return repairs.Row{}, fmt.Errorf("read the series: %w", err)
	}
	m := &givenSeriesMove{name: g.Series, from: b.SeriesID, fromSeq: b.SeriesSequence, position: g.Position}
	d.series = m
	var same []int
	m.to, same = givenSeriesTarget(all, g.Series, b)
	for _, id := range same {
		others, oerr := store.GetBooksBySeriesIDCore(id)
		if oerr != nil {
			return repairs.Row{}, fmt.Errorf("read the books of series %d: %w", id, oerr)
		}
		for i := range others {
			o := &others[i]
			if o.ID != b.ID && !o.IsSoftDeleted() && o.SeriesSequence != nil && *o.SeriesSequence == g.Position &&
				!sameVersionGroup(o.VersionGroupID, b.VersionGroupID) {
				return skip(junkSkipNeedsManual, fmt.Sprintf("%q already is number %d of %q", o.Title, g.Position, g.Series))
			}
		}
	}
	for _, s := range all {
		if b.SeriesID != nil && s.ID == *b.SeriesID {
			r.Current["series"] = s.Name
		}
	}
	r.Current["series_position"] = intPtrString(b.SeriesSequence)
	r.Proposed["series"], r.Proposed["series_position"] = g.Series, strconv.Itoa(g.Position)
	r.Reason = strings.Replace(r.Reason, "title given", "title, series and position given", 1)
	r.Fingerprint = junkFingerprint(r, strings.Join([]string{strings.TrimSpace("given " + g.RepairLock), intPtrString(b.SeriesID),
		intPtrString(b.SeriesSequence), g.Series, strconv.Itoa(g.Position)}, "\n"))
	return r, nil
}

// isLockOfRepair reports whether st carries the bare lock that operation opID set
// (no person's override value, no person's lock). An empty opID names none.
func isLockOfRepair(st *database.MetadataFieldState, opID string) bool {
	return opID != "" && st.IsRepairLock() && st.LockSource == database.RepairLockSource(opID)
}

// titleHeld reports whether a lock keeps bookID's title from being written: any
// lock or override, except the bare lock of the repair operation repairLock.
func titleHeld(states titleStateReader, bookID, repairLock string) (bool, error) {
	locks, err := database.LoadFieldLocks(states, bookID)
	if err != nil || !locks.Locked(database.FieldKeyTitle) {
		return false, err
	}
	if repairLock == "" || !locks.RepairLocked(database.FieldKeyTitle) {
		return true, nil
	}
	rows, err := states.GetMetadataFieldStates(bookID)
	if err != nil {
		return false, err
	}
	for i := range rows {
		if rows[i].Field == database.FieldKeyTitle {
			return !isLockOfRepair(&rows[i], repairLock), nil
		}
	}
	return true, nil
}

// givenSeriesMove is the series half of a given title.
type givenSeriesMove struct {
	name          string
	from, fromSeq *int
	to            int // 0: no series has the name yet, Apply creates it
	position      int
}

func sameVersionGroup(a, b *string) bool { return a != nil && b != nil && *a != "" && *a == *b }

// givenSeriesTarget picks the series row a book joins, 0 when none has the
// name. The library keeps one row per author, so several can share it: the
// book's own row wins, then its author's, then the oldest. same lists them all.
func givenSeriesTarget(all []database.Series, name string, b *database.Book) (target int, same []int) {
	rank := func(s database.Series) int {
		switch {
		case b.SeriesID != nil && s.ID == *b.SeriesID:
			return 0
		case b.AuthorID != nil && s.AuthorID != nil && *s.AuthorID == *b.AuthorID:
			return 1
		}
		return 2
	}
	best := 3
	for _, s := range all {
		if !strings.EqualFold(strings.TrimSpace(s.Name), name) {
			continue
		}
		same = append(same, s.ID)
		if k := rank(s); k < best || (k == best && s.ID < target) {
			best, target = k, s.ID
		}
	}
	return target, same
}

// applyGiven writes the title, the series and its position in one book write,
// journaled together, and locks all three so a rescan cannot put the file
// tag's values back. No tag and no file is written. The operation's revert
// undoes the book; a series created here stays, empty, for the series prune.
func (f *junkTitleFixer) applyGiven(w *repairs.Writer, store OpsStore, d *junkDecision) error {
	m := d.series
	to := m.to
	if to == 0 {
		// Shared by every row of the list, whoever its author is; CreateSeries
		// returns the row another worker made first.
		s, err := store.CreateSeries(m.name, nil)
		if err != nil {
			return fmt.Errorf("create series %q: %w", m.name, err)
		}
		if s == nil {
			return fmt.Errorf("create series %q: no row returned", m.name)
		}
		to = s.ID
	}
	var steps []repairs.BookStep
	step := func(field, from, next string) {
		if from != next {
			steps = append(steps, repairs.BookStep{BookID: d.bookID,
				Entry: repairs.UndoEntry{ChangeType: "metadata_update", Field: field, Old: from, New: next}})
		}
	}
	step("title", d.oldTitle, d.newTitle)
	step("series_id", intPtrString(m.from), strconv.Itoa(to))
	step("series_sequence", intPtrString(m.fromSeq), strconv.Itoa(m.position))
	err := w.JournalSteps(steps, func() ([]bool, error) {
		_, merr := w.Modify(d.bookID, func(cur *database.Book) error {
			if cur.Title != d.oldTitle || !sameIntPtr(cur.SeriesID, m.from) || !sameIntPtr(cur.SeriesSequence, m.fromSeq) {
				return fmt.Errorf("%w: the title, series or position moved", repairs.ErrChangedSincePlan)
			}
			locked, lerr := database.LockedUserFields(store, d.bookID)
			if lerr != nil {
				return fmt.Errorf("read field locks of %s: %w", d.bookID, lerr)
			}
			held, lerr := titleHeld(store, d.bookID, d.repairLock)
			if lerr != nil {
				return fmt.Errorf("read field locks of %s: %w", d.bookID, lerr)
			}
			if held || locked[database.FieldKeySeriesName] || locked[database.FieldKeySeriesPosition] {
				return fmt.Errorf("%w: the title or series is now locked", repairs.ErrChangedSincePlan)
			}
			id, pos := to, m.position
			cur.Title, cur.SeriesID, cur.SeriesSequence = d.newTitle, &id, &pos
			return nil
		})
		if merr != nil {
			return nil, merr
		}
		return slices.Repeat([]bool{true}, len(steps)), nil
	})
	if err != nil {
		return err
	}
	if err := w.LockFields(d.bookID, database.FieldKeyTitle, database.FieldKeySeriesName, database.FieldKeySeriesPosition); err != nil {
		return fmt.Errorf("%w: book %s written but not locked: %w", repairs.ErrPartiallyApplied, d.bookID, err)
	}
	return nil
}
