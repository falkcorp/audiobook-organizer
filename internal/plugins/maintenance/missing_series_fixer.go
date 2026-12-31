// file: internal/plugins/maintenance/missing_series_fixer.go
// guid: 0252f7b7-2b40-460f-9768-d748c3c97e3e

package maintenance

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/falkcorp/audiobook-organizer/internal/applygate"
	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/personname"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/mediacore/library"
)

// missingSeriesFixerID is the Repairs-lane id of the missing series fixer.
const missingSeriesFixerID = "maintenance.missing-series"

// Where a proposed series comes from; it is the row's class. Best first.
const (
	msFromHistory = "history" // the change history names the missing series itself
	msFromVersion = "version" // another version of the book is in a series
	msFromTags    = "tags"
	msFromFolder  = "folder"
	msNothing     = "no_name" // nothing names one: the dead link is cleared
)

// msSkipExists: the series a book was planned without exists again.
const msSkipExists = "skipped_series_exists"

// missingSeriesFixer gives books back the series they lost. Their series_id
// names a series row that does not exist: until 2026-08 a series delete counted
// its books through a filtered getter, and removed rows that hidden books, and
// some shown ones, still pointed at (issues 3026 and 6077).
//
// maintenance.series-phantom-repair counts such links and can clear them all, or
// recreate a series under a name typed per id. This fixer finds the name, one
// row per book. Sources, best first:
//
//   - the change history of any book that had the same dead id: a row that
//     carries the id and the name the series had. That is the series, so every
//     book with the id gets it, whatever its files say now;
//   - another version of the book (same version group and title) in a series;
//   - the book's file tags;
//   - its folder.
//
// A name of no letters ("002"), "The" or "Unknown album" is no series, and
// "(Unabridged)" is no part of one. Rows that spell one author's series
// differently ("Lanterns", "The Lanterns Series") get one spelling
// (msOneSpelling).
//
// The stored number is kept: it was the number in the lost series. A row whose
// sources disagree on the name or the number, whose name looks like a book's
// title or part (msOddName), whose deleted series the books name differently, or
// that only the folder names, is marked for review. When nothing gives a name, the row
// proposes to clear the link and the number.
//
// Trashed and merged-away books are not rows (their history is read). A locked
// series is never written. The undo of a row takes the new series away; it
// cannot put the dead link back.
type missingSeriesFixer struct{ p *Plugin }

func newMissingSeriesFixer(p *Plugin) *missingSeriesFixer { return &missingSeriesFixer{p: p} }

var _ repairs.Fixer = (*missingSeriesFixer)(nil)

// ITunesDatabaseOnly: the apply writes the series link and number in the
// database; no file is moved, retagged or removed.
func (f *missingSeriesFixer) ITunesDatabaseOnly() bool { return true }

func (f *missingSeriesFixer) ID() string    { return missingSeriesFixerID }
func (f *missingSeriesFixer) Title() string { return "Fix books whose series was deleted" }
func (f *missingSeriesFixer) Description() string {
	return "Books that point at a series the library no longer has, so they show none. One row per book, with the series " +
		"it proposes and where the name comes from: the change history of the deleted series, another version of the " +
		"book, the file tags or the folder. Rows whose sources disagree, " +
		"whose name looks like a title or a part, or that only the file tags or a folder name, are marked for review. Where nothing gives a name, the dead link is cleared. Books in the trash and locked series are left " +
		"alone. Apply links the book to the series of that name and author, and creates it when there is none."
}

// Meta implements repairs.Fixer.
func (f *missingSeriesFixer) Meta() repairs.Meta {
	return repairs.Meta{
		Group:   repairs.GroupSeries,
		Rank:    2,
		Summary: "Finds the series of books whose series was deleted.",
	}
}

// msName is a series name and the book's number in it, as one source gives it.
type msName struct {
	source, name string
	position     int
	// seriesID is set when the source is a live link to a series row.
	seriesID int
	detail   string
	// cut: the book's title stood beside the name and was taken off.
	cut bool
}

// msState is what Replan needs from plan time.
type msState struct {
	SeriesID int `json:"series_id"`
	// Was is the name the change history gives the missing series.
	Was string `json:"was,omitempty"`
	// As is the spelling the plan chose for all rows of one series, and AsID
	// the series row of it, 0 when there is none.
	As   string `json:"as,omitempty"`
	AsID int    `json:"as_id,omitempty"`
}

// msDecision is what Apply writes for one row; an empty name clears the link.
type msDecision struct {
	bookID   string
	authorID *int
	fromID   int
	fromSeq  *int
	name     string
	seriesID int
	toSeq    *int
}

// msHistory collects the names the change history gives missing series ids. The
// newest row wins: a series can have been renamed.
type msHistory struct {
	mu   sync.Mutex
	name map[int]string
	at   map[int]time.Time
}

func (h *msHistory) add(id *int, value *string, at time.Time) {
	if id == nil || value == nil {
		return
	}
	var name string
	if json.Unmarshal([]byte(*value), &name) != nil {
		return
	}
	// A writer that could not read the row wrote its id: "#123" or "123".
	if name = strings.TrimSpace(name); name == "" || strings.TrimPrefix(name, "#") == strconv.Itoa(*id) {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if have, ok := h.at[*id]; !ok || at.After(have) {
		h.name[*id], h.at[*id] = name, at
	}
}

// Plan lists every book outside the trash whose series does not exist.
func (f *missingSeriesFixer) Plan(ctx context.Context, _ json.RawMessage, rep repairs.Reporter) ([]repairs.Row, error) {
	st := f.p.fixerStores(ctx)
	store := st.OpsStore()
	if store == nil {
		return nil, fmt.Errorf("database not initialized")
	}
	// Books first: a series made while this runs is then in the later list, and
	// its books are not taken for orphans.
	live, err := store.GetAllBooksCoreComplete(0, 0)
	if err != nil {
		return nil, fmt.Errorf("list books: %w", err)
	}
	trashed, err := store.ListSoftDeletedBooks(0, 0, nil)
	if err != nil {
		return nil, fmt.Errorf("list books in the trash: %w", err)
	}
	all, err := store.GetAllSeries()
	if err != nil {
		return nil, fmt.Errorf("list series: %w", err)
	}
	if len(all) == 0 {
		return nil, fmt.Errorf("the library lists no series at all; refusing to call every link dead")
	}
	exists := make(map[int]bool, len(all))
	for i := range all {
		exists[all[i].ID] = true
	}
	var books []database.BookCore
	var holders []string
	visible := 0
	for i := range live {
		b := &live[i]
		if b.SeriesID == nil || exists[*b.SeriesID] {
			continue
		}
		holders = append(holders, b.ID)
		if b.IsRetired() {
			continue
		}
		books = append(books, *b)
		if b.IsPrimaryVersion == nil || *b.IsPrimaryVersion {
			visible++
		}
	}
	for i := range trashed {
		if b := &trashed[i]; b.SeriesID != nil && !exists[*b.SeriesID] {
			holders = append(holders, b.ID)
		}
	}
	if len(books) == 0 {
		return nil, nil
	}

	hist := &msHistory{name: map[int]string{}, at: map[int]time.Time{}}
	if err := taskkit.RunItems(ctx, rep, indexesOf(len(holders)), func(_ context.Context, i int) error {
		rows, herr := store.GetMetadataChangeHistory(holders[i], database.HistoryFieldSeries, swapHistoryAll)
		if herr != nil {
			return fmt.Errorf("read series history of %s: %w", holders[i], herr)
		}
		for _, r := range rows {
			if r.PreviousRef != nil {
				hist.add(r.PreviousRef.SeriesID, r.PreviousValue, r.ChangedAt)
			}
			if r.NewRef != nil {
				hist.add(r.NewRef.SeriesID, r.NewValue, r.ChangedAt)
			}
		}
		return nil
	}, taskkit.ItemsOptions{Concurrency: titleRepairWorkers()}); err != nil {
		return nil, err
	}

	names := newReparseNames(store)
	if names.ev, err = reparseEvidence(store); err != nil {
		return nil, err
	}
	rows := make([]repairs.Row, len(books))
	var done atomic.Int64
	// Each worker writes only rows[i] for its own i; names is locked.
	runErr := taskkit.RunItems(ctx, rep, indexesOf(len(books)), func(ctx context.Context, i int) error {
		defer done.Add(1)
		b := books[i]
		r, rerr := f.row(ctx, st, b, msState{SeriesID: *b.SeriesID, Was: hist.name[*b.SeriesID]}, names)
		if rerr != nil {
			r = repairs.Row{RowID: b.ID, BookIDs: []string{b.ID}, Title: b.Title, Skipped: "error",
				SkipReason: rerr.Error(), Reason: rerr.Error(), Risk: repairs.RiskReview}
			r.Fingerprint = msFingerprint(r, nil)
		}
		rows[i] = r
		return nil
	}, taskkit.ItemsOptions{
		Concurrency: titleRepairWorkers(),
		ErrMode:     taskkit.ErrModeCollect,
		// Label runs inside the workers: it reads only the atomic.
		Label: func(_, total int) string { return fmt.Sprintf("Books with a deleted series %d/%d", done.Load(), total) },
	})
	if runErr != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	msOneSpelling(rows, live, all)
	split := msSeriesNames(rows)
	among := msAmongRows(rows, live)
	for i := range rows {
		id := 0
		if d, ok := rows[i].Detail.(*msDecision); ok && d != nil {
			id = d.fromID
		}
		switch {
		case id == 0:
		case rows[i].Class != msNothing && rows[i].Class != msFromHistory && split[id] != "":
			msDoubt(&rows[i], split[id])
		}
		if d, ok := rows[i].Detail.(*msDecision); ok && d != nil && d.name != "" && rows[i].Class != msFromHistory {
			msDoubt(&rows[i], among(rows[i], d)...)
		}
	}
	if rep != nil {
		by := map[string]int{}
		for i := range rows {
			by[cmp.Or(rows[i].Skipped, rows[i].Class)]++
		}
		_ = rep.Log(slog.LevelInfo, fmt.Sprintf("%s: %d books outside the trash name a series that does not exist, %d of them shown and %d hidden versions; %v",
			missingSeriesFixerID, len(books), visible, len(books)-visible, by))
	}
	return rows, nil
}

// msOneSpelling gives the rows of one series, by name and author, one spelling:
// that of the author's series row with the most books, else the one most rows
// have. Without it an apply makes a series per spelling. A row whose name the
// change history gives has a vote and takes the spelling too.
func msOneSpelling(rows []repairs.Row, books []database.BookCore, all []database.Series) {
	key := func(author *int, name string) string { return intPtrString(author) + "\n" + msNameKey(name) }
	type spelling struct {
		name string
		id   int // the series row, 0 for a name only rows give
		n    int // its books, or its rows
	}
	better := func(a, b spelling) bool {
		if (a.id != 0) != (b.id != 0) {
			return a.id != 0
		}
		return cmp.Or(cmp.Compare(b.n, a.n), cmp.Compare(len(a.name), len(b.name)), cmp.Compare(a.name, b.name), cmp.Compare(a.id, b.id)) < 0
	}
	held := map[int]int{}
	for i := range books {
		if b := &books[i]; b.SeriesID != nil && !b.IsRetired() {
			held[*b.SeriesID]++
		}
	}
	votes := map[string]map[string]int{}
	for i := range rows {
		if d, ok := rows[i].Detail.(*msDecision); ok && d != nil && d.name != "" {
			k := key(d.authorID, d.name)
			if votes[k] == nil {
				votes[k] = map[string]int{}
			}
			votes[k][d.name]++
		}
	}
	best := map[string]spelling{}
	offer := func(k string, s spelling) {
		if have, ok := best[k]; !ok || better(s, have) {
			best[k] = s
		}
	}
	for k, names := range votes {
		for name, n := range names {
			offer(k, spelling{name: name, n: n})
		}
	}
	for i := range rows {
		// Another version's series row can be filed under another author.
		if d, ok := rows[i].Detail.(*msDecision); ok && d != nil && d.name != "" && d.seriesID != 0 {
			offer(key(d.authorID, d.name), spelling{name: d.name, id: d.seriesID, n: held[d.seriesID]})
		}
	}
	for i := range all {
		s := &all[i]
		if k := key(s.AuthorID, s.Name); votes[k] != nil && !msNoName(s.Name) && !msEdition.MatchString(s.Name) {
			offer(k, spelling{name: s.Name, id: s.ID, n: held[s.ID]})
		}
	}
	for i := range rows {
		r := &rows[i]
		d, ok := r.Detail.(*msDecision)
		if !ok || d == nil || d.name == "" {
			continue
		}
		s := best[key(d.authorID, d.name)]
		if s.name == d.name && (s.id == d.seriesID || s.id == 0) {
			continue
		}
		var st msState
		if json.Unmarshal(r.State, &st) != nil {
			continue
		}
		st.As, st.AsID = s.name, s.id
		state, err := json.Marshal(st)
		if err != nil {
			continue
		}
		r.State = state
		d.spell(r, s.name, s.id)
		r.Fingerprint = msFingerprint(*r, d)
	}
}

// spell gives the row the plan's spelling of its series.
func (d *msDecision) spell(r *repairs.Row, name string, id int) {
	if name != d.name {
		r.Evidence = append(r.Evidence, fmt.Sprintf("spelled %q like the author's other books, not %q", name, d.name))
	}
	d.name, d.seriesID = name, id
	r.Proposed["series"] = name
}

// msSeriesNames says, for each deleted series whose rows propose more than one
// name, which names there are: its books were all in one series.
func msSeriesNames(rows []repairs.Row) map[int]string {
	by := map[int]map[string]string{} // id -> key -> name as written first
	for i := range rows {
		d, ok := rows[i].Detail.(*msDecision)
		if !ok || d == nil || d.name == "" {
			continue
		}
		if by[d.fromID] == nil {
			by[d.fromID] = map[string]string{}
		}
		if key := msNameKey(d.name); by[d.fromID][key] == "" {
			by[d.fromID][key] = d.name
		}
	}
	split := map[int]string{}
	for id, names := range by {
		if len(names) < 2 {
			continue
		}
		all, more := slices.Sorted(maps.Values(names)), ""
		if len(all) > 5 {
			all, more = all[:5], ", ..."
		}
		split[id] = fmt.Sprintf("the books of the deleted series name different ones: %q%s", all, more)
	}
	return split
}

// msCrowd is how many books with one number, or none, in one series look like
// the parts of one book stored as books.
const msCrowd = 5

// msRealSeries is how many titles make a series row one that is really named
// after one of its books.
const msRealSeries = 3

// msAmongRows says what the library's other books tell about a row's name: it
// is the title of another book of the author (and no series of several books), or a crowd gets the same place in
// the series.
func msAmongRows(rows []repairs.Row, books []database.BookCore) func(repairs.Row, *msDecision) []string {
	titles := make(map[string]bool, len(books))
	inSeries := map[int]map[string]bool{} // series id -> its titles
	for i := range books {
		b := &books[i]
		if b.AuthorID != nil {
			titles[strconv.Itoa(*b.AuthorID)+"\n"+msNameKey(b.Title)] = true
		}
		if b.SeriesID != nil && !b.IsRetired() {
			if inSeries[*b.SeriesID] == nil {
				inSeries[*b.SeriesID] = map[string]bool{}
			}
			inSeries[*b.SeriesID][msNameKey(b.Title)] = true
		}
	}
	place := func(d *msDecision) string {
		return strings.Join([]string{msNameKey(d.name), intPtrString(d.authorID), intPtrString(d.toSeq)}, "\n")
	}
	crowd := map[string]int{}
	for i := range rows {
		if d, ok := rows[i].Detail.(*msDecision); ok && d != nil && d.name != "" {
			crowd[place(d)]++
		}
	}
	return func(r repairs.Row, d *msDecision) (out []string) {
		key := msNameKey(d.name)
		if key != msNameKey(r.Title) && len(inSeries[d.seriesID]) < msRealSeries && titles[intPtrString(d.authorID)+"\n"+key] {
			out = append(out, "another book of the author has this title")
		}
		if n := crowd[place(d)]; n >= msCrowd {
			out = append(out, fmt.Sprintf("%d books get this place in it, perhaps the parts of one book", n))
		}
		return out
	}
}

const msOnlyTags = "only the file tags name it"

// msDoubt marks a row that names a series for review, and says why.
func msDoubt(r *repairs.Row, doubts ...string) {
	if len(doubts) == 0 {
		return
	}
	if r.Risk == repairs.RiskReview {
		r.Reason += "; "
	} else {
		r.Reason += "; check it: "
	}
	r.Risk = repairs.RiskReview
	r.Reason += strings.Join(doubts, "; ")
}

// Replan decides one row again from the book as it is now.
func (f *missingSeriesFixer) Replan(ctx context.Context, _ json.RawMessage, planned repairs.Row, _ repairs.Reporter) (repairs.Row, error) {
	stores := f.p.fixerStores(ctx)
	store := stores.OpsStore()
	if store == nil {
		return repairs.Row{}, fmt.Errorf("database not initialized")
	}
	var st msState
	if err := json.Unmarshal(planned.State, &st); err != nil || st.SeriesID == 0 {
		return repairs.Row{}, fmt.Errorf("row %s carries no plan state", planned.RowID)
	}
	held := func(kind, why string) repairs.Row {
		r := repairs.Row{RowID: planned.RowID, BookIDs: []string{planned.RowID}, Title: planned.Title,
			Skipped: kind, SkipReason: why, Reason: why, Risk: repairs.RiskLow, State: planned.State}
		r.Fingerprint = msFingerprint(r, nil)
		return r
	}
	b, err := store.GetBookByID(planned.RowID)
	if err != nil {
		return repairs.Row{}, fmt.Errorf("read book %s: %w", planned.RowID, err)
	}
	if b == nil || b.IsRetired() {
		return held(junkSkipGone, "the book no longer exists"), nil
	}
	if b.SeriesID == nil || *b.SeriesID != st.SeriesID {
		return held(ansSkipNotLinked, fmt.Sprintf("the book no longer points at series %d", st.SeriesID)), nil
	}
	s, err := store.GetSeriesByID(st.SeriesID)
	if err != nil {
		return repairs.Row{}, fmt.Errorf("read series %d: %w", st.SeriesID, err)
	}
	if s != nil {
		return held(msSkipExists, fmt.Sprintf("series %d exists: %q", s.ID, s.Name)), nil
	}
	names := newReparseNames(store)
	if names.ev, err = reparseEvidence(store); err != nil {
		return repairs.Row{}, err
	}
	return f.row(ctx, stores, b.Core(), st, names)
}

// row builds the row of book b, whose series does not exist.
func (f *missingSeriesFixer) row(ctx context.Context, st FixerStores, b database.BookCore, state msState, names *reparseNames) (repairs.Row, error) {
	store := st.OpsStore()
	author := names.author(b.AuthorID)
	stateJSON, err := json.Marshal(state)
	if err != nil {
		return repairs.Row{}, err
	}
	r := repairs.Row{RowID: b.ID, BookIDs: []string{b.ID}, Title: b.Title, Author: author, Risk: repairs.RiskLow, State: stateJSON,
		Current:  map[string]string{"series": "", "series_id": strconv.Itoa(state.SeriesID), "series_sequence": intPtrString(b.SeriesSequence)},
		Evidence: []string{fmt.Sprintf("no series row %d", state.SeriesID)}}
	if b.IsPrimaryVersion != nil && !*b.IsPrimaryVersion {
		r.Evidence = append(r.Evidence, "a hidden version")
	}
	locked, err := database.LockedUserFields(store, b.ID)
	if err != nil {
		return repairs.Row{}, fmt.Errorf("read field locks of %s: %w", b.ID, err)
	}
	if locked[database.FieldKeySeriesName] || locked[database.FieldKeySeriesPosition] {
		r.Skipped, r.SkipReason = junkSkipUserLocked, "the series is locked; it is never rewritten"
		r.Reason = r.SkipReason
		r.Fingerprint = msFingerprint(r, nil)
		return r, nil
	}

	var found []msName
	add := func(n msName) {
		if n, ok := msClean(n, author, b.Title); ok {
			found = append(found, n)
			r.Evidence = append(r.Evidence, n.String())
		}
	}
	add(msName{source: msFromHistory, name: state.Was, detail: "the change history's name for the deleted series"})
	versions, err := msVersionNames(store, b)
	if err != nil {
		return repairs.Row{}, err
	}
	for _, n := range versions {
		add(n)
	}
	n, note, err := msTagName(ctx, store, b)
	if err != nil {
		return repairs.Row{}, err
	}
	add(n)
	if note != "" {
		r.Evidence = append(r.Evidence, note)
	}
	add(msFolderName(b, author, names.ev))

	d := &msDecision{bookID: b.ID, authorID: copyIntPtr(b.AuthorID), fromID: state.SeriesID, fromSeq: copyIntPtr(b.SeriesSequence)}
	r.Detail = d
	if len(found) == 0 {
		r.Class, r.Risk = msNothing, repairs.RiskReview
		r.Proposed = map[string]string{"series": "", "series_id": "", "series_sequence": ""}
		r.Reason = "nothing names the series the book was in; the dead link and the number are cleared"
		r.Fingerprint = msFingerprint(r, d)
		return r, nil
	}

	for _, n := range found {
		// The row's guard reads the book's path and its series, which is gone.
		if applygate.IsOwnerManualOnly("", n.name) {
			r.Skipped, r.SkipReason = repairs.SkipOwnerManual, fmt.Sprintf("%s: %q is a series the owner sorts by hand", n.source, n.name)
			r.Reason, r.Detail = r.SkipReason, nil
			r.Fingerprint = msFingerprint(r, nil)
			return r, nil
		}
	}

	best := found[0]
	r.Class = best.source
	d.name, d.seriesID = best.name, best.seriesID
	d.toSeq = copyIntPtr(b.SeriesSequence)
	if d.toSeq != nil && *d.toSeq <= 0 {
		d.toSeq = nil
	}
	var doubts []string
	if best.cut {
		doubts = append(doubts, "the book's title was taken off the name")
	}
	for _, n := range found {
		if !sameSeriesName(n.name, best.name) {
			// What the missing series was called is known; what a file says now
			// does not change it.
			if best.source != msFromHistory {
				doubts = append(doubts, fmt.Sprintf("%s: %q", n.source, n.name))
			}
			continue
		}
		switch {
		case n.position == 0:
		case d.toSeq == nil && msHalf(b, n.position) != "":
			// The row has no field for a half: no number is better than 2 for 2.5.
			doubts = append(doubts, fmt.Sprintf("the book is number %s, which is not filled in", msHalf(b, n.position)))
		case d.toSeq == nil:
			d.toSeq = &n.position
		case *d.toSeq != n.position:
			doubts = append(doubts, fmt.Sprintf("number %d is kept, and %s says %d", *d.toSeq, n.source, n.position))
		}
	}
	if d.toSeq == nil {
		d.toSeq = copyIntPtr(b.SeriesSequence)
	} else if half := msHalf(b, *d.toSeq); half != "" {
		doubts = append(doubts, fmt.Sprintf("number %d is kept, and the book is number %s", *d.toSeq, half))
	}
	if best.source != msFromHistory {
		doubts = append(doubts, msOddName(best.name, b.Title, author, d.toSeq)...)
	}
	switch best.source {
	case msFromFolder:
		doubts = append(doubts, "only the folder names it")
	case msFromTags:
		// Half of these were wrong in a real library: a title, a collection, a
		// publisher, or the tags of another book's files.
		doubts = append(doubts, msOnlyTags)
	}
	r.Proposed = map[string]string{"series": d.name, "series_sequence": intPtrString(d.toSeq)}
	r.Reason = fmt.Sprintf("the series was deleted; the %s gives %q", best.source, d.name)
	msDoubt(&r, doubts...)
	if d.seriesID == 0 {
		s, serr := store.GetSeriesByName(d.name, b.AuthorID)
		if serr != nil {
			return repairs.Row{}, fmt.Errorf("read series %q: %w", d.name, serr)
		}
		if s != nil {
			d.seriesID = s.ID
		}
	}
	if state.As != "" && sameSeriesName(state.As, d.name) {
		id := 0
		if state.AsID != 0 {
			s, serr := store.GetSeriesByID(state.AsID)
			if serr != nil {
				return repairs.Row{}, fmt.Errorf("read series %d: %w", state.AsID, serr)
			}
			if s != nil && s.Name == state.As {
				id = s.ID
			}
		}
		if id == 0 {
			s, serr := store.GetSeriesByName(state.As, b.AuthorID)
			if serr != nil {
				return repairs.Row{}, fmt.Errorf("read series %q: %w", state.As, serr)
			}
			if s != nil {
				id = s.ID
			}
		}
		d.spell(&r, state.As, id)
	}
	if d.seriesID != 0 {
		r.Evidence = append(r.Evidence, fmt.Sprintf("links to series row %d", d.seriesID))
	} else {
		r.Evidence = append(r.Evidence, "the author has no series of that name; it is created")
	}
	r.Fingerprint = msFingerprint(r, d)
	return r, nil
}

func (n msName) String() string {
	s := fmt.Sprintf("%s: %q", n.source, n.name)
	if n.position > 0 {
		s += " number " + strconv.Itoa(n.position)
	}
	if n.detail != "" {
		s += " (" + n.detail + ")"
	}
	return s
}

// msClean applies the scanner's rules for a series name (resolveSeriesID): no
// narrator credit, no author's name, and a number at its end is the book's
// place, not part of the name. A live series row's name is taken as it is,
// unless it is no name of a series or carries an edition.
func msClean(n msName, author, title string) (msName, bool) {
	n.name = strings.TrimSpace(n.name)
	if bare := strings.TrimSpace(msEdition.ReplaceAllString(n.name, "")); bare != n.name {
		n.name, n.seriesID = bare, 0
	}
	if rest, ok := msWithoutTitle(n.name, title); ok {
		n.name, n.seriesID, n.cut = rest, 0, true
	}
	if metadata.IsCreditSeriesName(n.name) || msNoName(n.name) {
		return n, false
	}
	if n.seriesID == 0 {
		if c := metadata.StripSeriesContaminationWith(n.name, metadata.SeriesHints{Titles: []string{title}, Author: author}); !c.Flag && c.Name != "" && c.Changed(n.name) {
			n.name = c.Name
			if p, err := strconv.Atoi(c.Position); err == nil && p > 0 && n.position == 0 {
				n.position = p
			}
		}
	}
	return n, !personname.NamesCredit(n.name, author)
}

var (
	msEdition = regexp.MustCompile(`(?i)\s*[(\[]\s*(?:un)?abridged(?:\s+edition)?\s*[)\]]`)
	msUnknown = regexp.MustCompile(`(?i)^(?:the|an?|unknown(?:\s+(?:album|artist|author|series|title))?(?:\s*[(\[].*)?)$`)
	msTrack   = regexp.MustCompile(`(?i)^(?:book|part|vol(?:ume)?|dis[ck]|cd|chapter|track|episode)\W*\d+$`)
	msEpisode = regexp.MustCompile(`(?i)\b(?:book|part|vol(?:ume)?|episode)\s+[ivx]+$`)
	msYear    = regexp.MustCompile(`^[1-9]\d{3}$`)
	// msKind is a name that says what a recording is, not what it is part of.
	msKind = regexp.MustCompile(`(?i)^(?:(?:radio|audio|full[\s-]cast)\s*(?:drama|play|theat(?:er|re)|show|production)s?|full[\s-]cast|(?:graphic\s*)?audio\s?books?|graphic\s*audio|dramati[sz](?:ed|ation)(?:\s+adaptations?)?|podcasts?|(?:un)?abridged|(?:science\s+|non-?\s?)?fiction|sci-?\s?fi|(?:urban\s+|epic\s+|dark\s+)?fantasy|litrpg|gamelit|romance|horror|thrillers?|myster(?:y|ies)|biograph(?:y|ies)|memoirs?|history|classics?|singles?|short\s+stor(?:y|ies)|novellas?|children'?s?)$`)
	// msFraction is a number with a fraction.
	msFraction = regexp.MustCompile(`(?:^|[^\d.])(\d{1,3})\.(\d{1,2})(?:[^\d.]|$)`)
)

// msNoName reports a text no series is called by: nothing, no letter in it
// ("002", "- 02/16"), an article alone, a player's "Unknown album" or a place
// without a series ("Book 06"). Four
// digits can be a name ("1632").
func msNoName(name string) bool {
	return msUnknown.MatchString(name) || msTrack.MatchString(name) ||
		!strings.ContainsFunc(name, unicode.IsLetter) && !msYear.MatchString(name)
}

// msWithoutTitle takes the book's title off a name that is written as "title:
// series" or "series - title".
func msWithoutTitle(name, title string) (string, bool) {
	// Colons a file name can hold stand for the real one.
	name = strings.NewReplacer("꞉", ":", "：", ":").Replace(name)
	for _, sep := range []string{": ", " - ", " – "} {
		if head, rest, ok := strings.Cut(name, sep); ok && sameSeriesName(head, title) && !msNoName(strings.TrimSpace(rest)) {
			return strings.TrimSpace(rest), true
		}
		if i := strings.LastIndex(name, sep); i > 0 && sameSeriesName(name[i+len(sep):], title) && !msNoName(strings.TrimSpace(name[:i])) {
			return strings.TrimSpace(name[:i]), true
		}
	}
	return name, false
}

// msHalf is the book's number with a fraction, "2.5" for 2, as its title, file or
// folder writes it, or "". A book that has the fraction stored needs none.
func msHalf(b database.BookCore, position int) string {
	if b.SeriesPositionRaw != nil && strings.TrimSpace(*b.SeriesPositionRaw) != "" {
		return ""
	}
	file := filepath.Base(b.FilePath)
	for _, text := range []string{b.Title, strings.TrimSuffix(file, filepath.Ext(file)), filepath.Base(filepath.Dir(b.FilePath))} {
		for _, m := range msFraction.FindAllStringSubmatch(text, -1) {
			if n, err := strconv.Atoi(m[1]); err == nil && n == position && strings.Trim(m[2], "0") != "" {
				return strconv.Itoa(n) + "." + strings.TrimRight(m[2], "0")
			}
		}
	}
	return ""
}

// msTwice reports a name that starts with the same words twice.
func msTwice(name string) bool {
	w := strings.Fields(strings.ToLower(name))
	for n := 1; 2*n <= len(w); n++ {
		if slices.Equal(w[:n], w[n:2*n]) {
			return true
		}
	}
	return false
}

// msOddName says what about a proposed name needs a look: it reads like the
// title or a part of one book, a genre or a kind of recording, it carries the
// author, or the title carries another number.
func msOddName(name, title, author string, seq *int) []string {
	var out []string
	switch who := personname.LettersKey(author); {
	case msKind.MatchString(name):
		out = append(out, "the name is a genre or a kind of recording")
	case len([]rune(who)) > 4 && strings.Contains(personname.LettersKey(name), who):
		out = append(out, "the name carries the author's name")
	case msTwice(name):
		out = append(out, "the name says the same words twice")
	}
	c := metadata.StripSeriesContaminationWith(name, metadata.SeriesHints{})
	switch {
	case metadata.SameBookName(name, title), sameSeriesName(name, title):
		out = append(out, "the name is the book's own title")
	case len([]rune(personname.LettersKey(title))) > 4 && strings.Contains(personname.LettersKey(name), personname.LettersKey(title)):
		out = append(out, "the name carries the book's title")
	case strings.ContainsFunc(name, unicode.IsDigit), msEpisode.MatchString(name):
		out = append(out, "the name has a number in it")
	case name == strings.ToLower(name):
		out = append(out, "the name is written like a genre")
	case metadata.IsJunkSeriesBase(name), c.Flag, c.Changed(name),
		strings.Count(name, "(") != strings.Count(name, ")"), strings.Count(name, "[") != strings.Count(name, "]"):
		out = append(out, "the name reads like a title or a part of a book")
	}
	if t := metadata.StripSeriesContaminationWith(title, metadata.SeriesHints{}); seq != nil && t.Position != "" && t.Position != strconv.Itoa(*seq) {
		out = append(out, fmt.Sprintf("the title says number %s", t.Position))
	}
	return out
}

// sameSeriesName reports whether two names are one series', apart from case,
// punctuation, "The" in front and "Series" behind.
func sameSeriesName(a, b string) bool {
	return msNameKey(a) == msNameKey(b)
}

func msNameKey(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.TrimSuffix(strings.TrimPrefix(s, "the "), " series")
	return cmp.Or(personname.LettersKey(s), s)
}

// msVersionNames is the series of the book's other versions. A version group can
// hold another book by mistake, so only a version with the same title counts.
func msVersionNames(store OpsStore, b database.BookCore) ([]msName, error) {
	if b.VersionGroupID == nil || *b.VersionGroupID == "" {
		return nil, nil
	}
	group, err := store.GetBooksByVersionGroup(*b.VersionGroupID)
	if err != nil {
		return nil, fmt.Errorf("read version group %s: %w", *b.VersionGroupID, err)
	}
	slices.SortFunc(group, func(x, y database.Book) int { return strings.Compare(x.ID, y.ID) })
	var out []msName
	for i := range group {
		o := &group[i]
		if o.ID == b.ID || o.IsRetired() || o.SeriesID == nil || !metadata.SameBookName(o.Title, b.Title) {
			continue
		}
		s, err := store.GetSeriesByID(*o.SeriesID)
		if err != nil {
			return nil, fmt.Errorf("read series %d: %w", *o.SeriesID, err)
		}
		if s == nil {
			continue
		}
		n := msName{source: msFromVersion, name: s.Name, seriesID: s.ID, detail: "version " + o.ID}
		if o.SeriesSequence != nil {
			n.position = *o.SeriesSequence
		}
		out = append(out, n)
	}
	return out, nil
}

// msTagName is the series the book's first present file names. A file that
// cannot be read is no reason to hold the row; the note says so.
func msTagName(ctx context.Context, store OpsStore, b database.BookCore) (msName, string, error) {
	files, err := store.GetBookFiles(b.ID)
	if err != nil {
		return msName{}, "", fmt.Errorf("list files of %s: %w", b.ID, err)
	}
	path := ""
	for i := range files {
		if !files[i].Missing && files[i].FilePath != "" {
			path = files[i].FilePath
			break
		}
	}
	if path == "" {
		return msName{}, "no file to read tags from", nil
	}
	m, err := library.Call(ctx, tagReadTimeout, func() (metadata.Metadata, error) { return metadata.ExtractMetadata(path, nil) })
	if err != nil {
		if ctx.Err() != nil {
			return msName{}, "", ctx.Err()
		}
		return msName{}, fmt.Sprintf("tags of %s not read: %v", filepath.Base(path), err), nil
	}
	name, pos := m.SeriesApartFrom(b.Title)
	return msName{source: msFromTags, name: name, position: pos, detail: filepath.Base(path)}, "", nil
}

// msFolderName is the series the book's folder names.
func msFolderName(b database.BookCore, author string, ev metadata.NameEvidence) msName {
	dir := reparseFolderDir(b.FilePath)
	if b.FilePath == "" {
		return msName{}
	}
	if n, ok := metadata.ReadNumberedFolder(dir, []string{author}); ok {
		return msName{source: msFromFolder, name: n.Series, position: n.Position, detail: dir}
	}
	fm, err := metadata.ExtractMetadataFromFolderWith(dir, ev)
	if err != nil || fm == nil || metadata.SameBookName(fm.SeriesName, b.Title) {
		return msName{}
	}
	return msName{source: msFromFolder, name: fm.SeriesName, position: fm.SeriesPosition, detail: dir}
}

// msFingerprint hashes a row's decision. It leaves out whether the series row
// exists already: applying one book of a series creates it for the others.
func msFingerprint(r repairs.Row, d *msDecision) string {
	key := []string{r.RowID, r.Class, r.Skipped, string(r.State)}
	if d != nil {
		key = append(key, d.name, intPtrString(d.toSeq), intPtrString(d.fromSeq), intPtrString(d.authorID))
	}
	sum := sha256.Sum256([]byte(strings.Join(key, "\n")))
	return hex.EncodeToString(sum[:])[:32]
}

// Writes implements repairs.Fixer: CreateSeries (series) and JournalSteps
// (operations) beside the book.
func (f *missingSeriesFixer) Writes() []bookres.Resource {
	return []bookres.Resource{bookres.Series, bookres.Operations}
}

// Apply links the book to the proposed series, or clears its dead link.
func (f *missingSeriesFixer) Apply(ctx context.Context, w *repairs.Writer, fresh repairs.Row) error {
	d, ok := fresh.Detail.(*msDecision)
	if !ok || d == nil {
		return fmt.Errorf("%s: row %s carries no decision", missingSeriesFixerID, fresh.RowID)
	}
	store := f.p.fixerStores(ctx).OpsStore()
	var toID *int
	switch {
	case d.name == "":
	case d.seriesID != 0:
		toID = &d.seriesID
	default:
		if err := w.Beat("series " + d.name); err != nil {
			return err
		}
		// Returns the row when another book of this apply has made it.
		s, err := store.CreateSeries(d.name, d.authorID)
		if err != nil {
			return fmt.Errorf("create series %q: %w", d.name, err)
		}
		toID = &s.ID
	}
	steps := []repairs.BookStep{{BookID: d.bookID, Entry: repairs.UndoEntry{ChangeType: "metadata_update", Field: "series_id",
		Old: strconv.Itoa(d.fromID), New: intPtrString(toID)}}}
	if !sameIntPtr(d.fromSeq, d.toSeq) {
		steps = append(steps, repairs.BookStep{BookID: d.bookID, Entry: repairs.UndoEntry{ChangeType: "metadata_update",
			Field: "series_sequence", Old: intPtrString(d.fromSeq), New: intPtrString(d.toSeq)}})
	}
	return w.JournalSteps(steps, func() ([]bool, error) {
		_, err := w.ModifyLive(d.bookID, func(b *database.Book) error {
			if b.SeriesID == nil || *b.SeriesID != d.fromID || !sameIntPtr(b.SeriesSequence, d.fromSeq) {
				return fmt.Errorf("%w: book %s series changed", repairs.ErrChangedSincePlan, d.bookID)
			}
			locked, lerr := database.LockedUserFields(store, d.bookID)
			if lerr != nil {
				return fmt.Errorf("read field locks of %s: %w", d.bookID, lerr)
			}
			if locked[database.FieldKeySeriesName] || locked[database.FieldKeySeriesPosition] {
				return fmt.Errorf("%w: the series is now locked", repairs.ErrChangedSincePlan)
			}
			b.SeriesID, b.SeriesSequence = copyIntPtr(toID), copyIntPtr(d.toSeq)
			return nil
		})
		if err != nil {
			return nil, err
		}
		return slices.Repeat([]bool{true}, len(steps)), nil
	})
}
