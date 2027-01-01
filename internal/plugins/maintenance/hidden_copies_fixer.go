// file: internal/plugins/maintenance/hidden_copies_fixer.go
// guid: d6d42ce7-18c5-4310-b16f-088d61ae3fd8

package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/audioguard"
	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/versionprimary"
)

const hiddenCopiesFixerID = "maintenance.hidden-copies"

// Classes of a hidden-copies row.
const (
	// hcClassDeadListed: Audiobookshelf lists a copy that has no audio.
	hcClassDeadListed = "dead_copy_listed"
	// hcClassNotListed: Audiobookshelf lists no copy at all.
	hcClassNotListed = "no_copy_listed"
	hcClassError     = "error"
)

// Hold kinds.
const (
	hcSkipCovered       = "playable_copy_listed"
	hcSkipNotOrganized  = "best_copy_not_organized"
	hcSkipLength        = "length_mismatch"
	hcSkipNotOnDisk     = "files_not_as_recorded"
	hcSkipShell         = "retired_shell"
	hcSkipTooMany       = "too_many_linked_books"
	hcSkipNoHiddenAudio = "no_hidden_audio"
	hcSkipQuarantined   = "still_not_listed"
	// hcSkipOtherTitle: the same recording is listed as another title.
	hcSkipOtherTitle = "listed_under_another_title"
	// hcSkipSecondCopy: another row of the plan brings back this recording.
	hcSkipSecondCopy = "another_copy_comes_back"
	hcSkipError      = "error"
)

// Flags.
const (
	// hcFlagDeadElsewhere: a listed copy with no audio sits in ANOTHER version
	// group. Bringing the good copy back does not hide it.
	hcFlagDeadElsewhere = "dead_copy_stays_listed"
	// hcFlagLongerRecorded: some copy of the book was once longer than this one.
	hcFlagLongerRecorded = "longer_copy_recorded"
)

const (
	// hcMaxCluster is the most linked books one row decides. A larger set is
	// not one book: a false mark or a generic title joined several.
	hcMaxCluster = 40
	// A copy is whole when its length is at least hcMinPermille of the length
	// it is compared with, and at most hcMaxPermille of Audible's: more than
	// that is a row that holds the book twice, or two books.
	hcMinPermille = 950
	hcMaxPermille = 1100
	// hcIndexTTL is how long Replan reuses the listing that says which books
	// are linked. Every fact a row is decided from is read fresh.
	hcIndexTTL = time.Minute
)

// hiddenCopiesFixer makes one good copy of a book its main version when
// Audiobookshelf lists no copy of the book that has audio.
//
// WHY THESE BOOKS EXIST. The same-metadata merge (MATCH-4) kept a survivor
// that was not always the copy with the audio: the survivor lost its files or
// was never organized, and the copy that is whole and in the library stayed
// marked as merged, not primary, and so unlisted. The people using the app see
// a book that does not play, or no book.
//
// WHY NOT version-group-primary-repair. That repair decides one version group
// at a time. It does not read a group whose single main version has lost its
// files, and it only reports a copy merged into a book of another group. The
// good copy here is usually alone in its group, its mark leading to another
// one, and a book can have several hidden copies in several groups, of which
// exactly one may come back. So the unit here is every book linked by a
// version group, a merged mark, the same metadata record, or the same title and
// author. The ranking and
// the writes are that repair's own (versionprimary.Elect, vgApplier.write).
//
// The last two links only ever keep books hidden: they find the listed copy that
// already covers the book, or the second hidden copy that would become a double.
// The metadata record also keeps the copies linked after an apply has removed
// the mark that joined them, since the same-metadata merge is what wrote it.
//
// WHAT IT WRITES. The winner becomes the explicit main version and loses its
// mark, and the other members of its OWN version group stop being primary. No
// other group, no library state, no file and no file record is touched, and
// nothing is merged or trashed. Undo is per book, from its change history, as
// for version-group-primary-repair.
//
// WHAT IT HOLDS. A best copy that is not organized
// (maintenance.repair-library-state settles that first), one shorter or much
// longer than the book is known to be, one whose files are not on disk at
// their recorded size, one that Audiobookshelf already lists under another
// title (hcListedElsewhere), a second hidden copy of a recording another row
// brings back (hcHoldSecondCopies), and a set of links too large to be one book.
//
// CONCURRENCY. The plan is a bounded pool over the link sets, which are
// disjoint; a worker writes only its own row slot and nothing is written to a
// book.
type hiddenCopiesFixer struct {
	p *Plugin
	// root and probe replace the library root and ffprobe when set (tests).
	root  string
	probe versionprimary.ChapterProber

	mu      sync.Mutex
	index   map[string][]string
	listed  []hcListedBook
	indexed time.Time
}

func newHiddenCopiesFixer(p *Plugin) *hiddenCopiesFixer { return &hiddenCopiesFixer{p: p} }

var _ repairs.Fixer = (*hiddenCopiesFixer)(nil)

func (f *hiddenCopiesFixer) ID() string    { return hiddenCopiesFixerID }
func (f *hiddenCopiesFixer) Title() string { return "Fix books whose good copy is hidden" }
func (f *hiddenCopiesFixer) Description() string {
	return "Books whose only copy with audio is hidden: Audiobookshelf lists a copy that has no files, or no copy at " +
		"all, while a whole copy sits in the library marked as merged or not as the main version. Apply makes the best " +
		"such copy the main version of its group and removes its merged mark. One copy is brought back per book. " +
		"Nothing is merged, trashed or moved. A copy that is not organized, is shorter than the book, is already listed under another " +
		"title, or whose files are not on disk as recorded is listed held and is not written."
}

// Meta implements repairs.Fixer.
func (f *hiddenCopiesFixer) Meta() repairs.Meta {
	return repairs.Meta{
		Group:   repairs.GroupVersions,
		Rank:    6,
		Summary: "Lists the good copy of a book again when the only listed copy has no audio.",
	}
}

func (f *hiddenCopiesFixer) loader(ctx context.Context, rep repairs.Reporter) (OpsStore, versionprimary.Loader, error) {
	store, l, err := copyLoader(f.p.fixerStores(ctx), hiddenCopiesFixerID, f.root, rep)
	if err == nil && f.probe != nil {
		l.Probe = f.probe
	}
	return store, l, err
}

// copyLoader is the store and the signal loader a fixer that ranks copies reads
// through. root replaces the library root when set (tests).
func copyLoader(st FixerStores, id, root string, rep repairs.Reporter) (OpsStore, versionprimary.Loader, error) {
	if st == nil || st.OpsStore() == nil || st.VersionPrimaryStore() == nil {
		return nil, versionprimary.Loader{}, fmt.Errorf("%s: database not initialized", id)
	}
	l := versionprimary.Loader{Files: st.OpsStore(), Chapters: st.VersionPrimaryStore(), RootDir: root}
	if l.RootDir == "" {
		l.RootDir = libroot.Dir()
	}
	probe, err := versionprimary.FFprobeChapterCounter()
	if err != nil {
		_ = rep.Log(slog.LevelWarn, fmt.Sprintf("%s: ffprobe unavailable (%v); chapter counts come from the chapter table", id, err))
	} else {
		l.Probe = probe
	}
	return st.OpsStore(), l, nil
}

// links groups every book that is not in the trash with the books it is linked
// to. The result maps a book to its set; the sets are disjoint.
// listed is every book Audiobookshelf lists with audio, from the same listing.
func (f *hiddenCopiesFixer) links(ctx context.Context, store OpsStore, reuse bool) (sets map[string][]string, listed []hcListedBook, cores []database.BookCore, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if reuse && f.index != nil && time.Since(f.indexed) < hcIndexTTL {
		return f.index, f.listed, nil, nil
	}
	cores, err = store.GetAllBooksCoreComplete(0, 0)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("list books: %w", err)
	}
	if listed, err = hcListed(ctx, store, cores); err != nil {
		return nil, nil, nil, err
	}
	f.index, f.listed, f.indexed = hcLinks(cores), listed, time.Now()
	return f.index, f.listed, cores, nil
}

// hcLinks is the union of the four links over cores. A trashed book is in no
// set, but a mark leading through it still links the books on both sides.
func hcLinks(cores []database.BookCore) map[string][]string {
	parent := make(map[string]string, len(cores))
	var find func(string) string
	find = func(k string) string {
		p, ok := parent[k]
		if !ok || p == k {
			parent[k] = k
			return k
		}
		root := find(p)
		parent[k] = root
		return root
	}
	union := func(a, b string) { parent[find(a)] = find(b) }
	for i := range cores {
		b := &cores[i]
		if mark := mcDeref(b.MergedIntoBookID); mark != "" {
			union(b.ID, mark)
		}
		if b.IsSoftDeleted() {
			continue
		}
		if g := mcDeref(b.VersionGroupID); g != "" {
			union(b.ID, "g|"+g)
		}
		if h := mcDeref(b.MetadataSourceHash); h != "" {
			union(b.ID, "h|"+h)
		}
		if t := dcTitleKey(b.Title); t != "" && b.AuthorID != nil {
			union(b.ID, "t|"+strconv.Itoa(*b.AuthorID)+"|"+t)
		}
	}
	sets := map[string][]string{}
	for i := range cores {
		if !cores[i].IsSoftDeleted() {
			root := find(cores[i].ID)
			sets[root] = append(sets[root], cores[i].ID)
		}
	}
	out := make(map[string][]string, len(cores))
	for _, ids := range sets {
		sort.Strings(ids)
		for _, id := range ids {
			out[id] = ids
		}
	}
	return out
}

// hcMayBeHidden is the cheap test for a book this fixer could bring back: it
// is unlisted because it is marked merged or is not the main version. A book
// that is only waiting to be organized is not hidden by a merge.
func hcMayBeHidden(b *database.BookCore) bool {
	return !b.IsSoftDeleted() && !database.ABSLibraryFilter().MatchesCore(b) &&
		(mcDeref(b.MergedIntoBookID) != "" || !database.EffectiveIsPrimaryVersion(b.IsPrimaryVersion))
}

// Plan lists every book with a hidden copy and no playable listed one. It is
// the dry run.
func (f *hiddenCopiesFixer) Plan(ctx context.Context, _ json.RawMessage, rep repairs.Reporter) ([]repairs.Row, error) {
	store, loader, err := f.loader(ctx, rep)
	if err != nil {
		return nil, err
	}
	links, listed, cores, err := f.links(ctx, store, false)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var sets [][]string
	for i := range cores {
		if !hcMayBeHidden(&cores[i]) {
			continue
		}
		if ids := links[cores[i].ID]; !seen[ids[0]] {
			seen[ids[0]] = true
			sets = append(sets, ids)
		}
	}
	rows := make([]*repairs.Row, len(sets))
	var done atomic.Int64
	runErr := taskkit.RunItems(ctx, rep, indexesOf(len(sets)), func(ictx context.Context, i int) error {
		defer done.Add(1)
		row, err := hcDecide(ictx, store, loader, listed, sets[i], "")
		if err != nil {
			row = smHeld(repairs.Row{RowID: sets[i][0], BookIDs: []string{sets[i][0]}, Class: hcClassError}, hcSkipError, err.Error())
		}
		if row.Skipped != hcSkipCovered && row.Skipped != hcSkipNoHiddenAudio {
			rows[i] = &row
		}
		return nil
	}, taskkit.ItemsOptions{
		Concurrency: min(runtime.NumCPU(), 8),
		ErrMode:     taskkit.ErrModeCollect,
		// Label runs inside the workers: it reads only the atomic.
		Label: func(_, total int) string { return fmt.Sprintf("Hidden copies %d/%d", done.Load(), total) },
	})
	if runErr != nil {
		return nil, runErr
	}
	if err := hcHoldSecondCopies(store, rows); err != nil {
		return nil, err
	}
	var out []repairs.Row
	holds := map[string]int{}
	for _, r := range rows {
		if r != nil {
			out = append(out, *r)
			if r.Skipped != "" {
				holds[r.Skipped]++
			}
		}
	}
	_ = rep.Log(slog.LevelInfo, fmt.Sprintf("%s: %d set(s) of linked books with an unlisted copy; %d have no playable listed copy; held %s",
		hiddenCopiesFixerID, len(sets), len(out), mcCounts(holds)))
	return out, nil
}

// Replan decides the row's set of books again, by the code Plan runs. Which
// books are linked may come from a listing up to hcIndexTTL old; the books,
// their files and their groups are read now.
func (f *hiddenCopiesFixer) Replan(ctx context.Context, _ json.RawMessage, planned repairs.Row, rep repairs.Reporter) (repairs.Row, error) {
	store, loader, err := f.loader(ctx, rep)
	if err != nil {
		return repairs.Row{}, err
	}
	links, listed, _, err := f.links(ctx, store, true)
	if err != nil {
		return repairs.Row{}, err
	}
	ids := links[planned.RowID]
	if len(ids) == 0 {
		ids = []string{planned.RowID}
	}
	return hcDecide(ctx, store, loader, listed, ids, planned.RowID)
}

// Writes implements repairs.Fixer: Modify only: nothing beyond its books.
func (f *hiddenCopiesFixer) Writes() []bookres.Resource { return nil }

// Apply crowns the winner through version-group-primary-repair's writer, which
// re-reads the group and compares each member under its write lock.
func (f *hiddenCopiesFixer) Apply(ctx context.Context, w *repairs.Writer, fresh repairs.Row) error {
	g, ok := fresh.Detail.(*vgRepairGroupReport)
	if fresh.Skipped != "" || !ok || g == nil {
		return fmt.Errorf("%s: row %s is held and is never written", hiddenCopiesFixerID, fresh.RowID)
	}
	store := f.p.fixerStores(ctx).OpsStore()
	if store == nil {
		return fmt.Errorf("%s: database not initialized", hiddenCopiesFixerID)
	}
	a := &vgApplier{store: store, apply: true, writer: w, paths: repairs.NewPathResolver()}
	if g.GroupID != "" {
		a.write(g.GroupID, g.planned, g)
		return vgWriteErr(g)
	}
	// A book in no version group has nothing to demote.
	_, err := a.modify(g.WinnerID, vgKeyOf(&g.planned[0]), true, nil, g.Kind == vgDecisionRevive)
	if errors.Is(err, errVGChangedSincePlan) {
		return repairs.ErrChangedSincePlan
	}
	return err
}

// hcCopy is one book of a set.
type hcCopy struct {
	book    *database.Book
	present []database.BookFile
	// secs is the length of the files present, everSecs the length the book's
	// records describe, missing files included. 0 is unknown.
	secs, everSecs int
	listed         bool
}

func hcSeconds(rt database.BookRuntime) int {
	if s, ok := rt.KnownSeconds(); ok {
		return s
	}
	return 0
}

// hcLengthProblem says why c is not known to be the whole book, "" when it is
// or nothing contradicts it. known reports whether a length was compared.
func hcLengthProblem(c *hcCopy, longest int) (why string, known bool) {
	if c.secs == 0 {
		return "", false
	}
	if c.book.AudibleRuntimeMin != nil && *c.book.AudibleRuntimeMin > 0 {
		want := *c.book.AudibleRuntimeMin * 60
		if c.secs*1000 < want*hcMinPermille || c.secs*1000 > want*hcMaxPermille {
			return fmt.Sprintf("%s has %d seconds of audio and Audible lists %d", c.book.ID, c.secs, want), true
		}
		return "", true
	}
	if c.secs*1000 < longest*hcMinPermille {
		return fmt.Sprintf("%s has %d seconds of audio and another copy has or had %d", c.book.ID, c.secs, longest), true
	}
	return "", longest > c.secs
}

// hcDecide reads one set of linked books and decides its row. rowID keeps the
// planned row's id on a re-plan, so a different winner shows as a change.
func hcDecide(ctx context.Context, store OpsStore, loader versionprimary.Loader, listed []hcListedBook, ids []string, rowID string) (repairs.Row, error) {
	r := repairs.Row{RowID: rowID, Risk: repairs.RiskLow, Class: hcClassNotListed, Current: map[string]string{}}
	filter := database.ABSLibraryFilter()
	var copies []*hcCopy
	longest := 0
	for _, id := range ids {
		b, err := store.GetBookByID(id)
		if err != nil {
			return r, fmt.Errorf("read book %s: %w", id, err)
		}
		if b == nil || b.IsSoftDeleted() {
			continue
		}
		files, err := store.GetBookFiles(id)
		if err != nil {
			return r, fmt.Errorf("read files of %s: %w", id, err)
		}
		c := &hcCopy{book: b, present: smPresent(files), listed: filter.Matches(b)}
		if c.listed && len(c.present) > 0 {
			if r.RowID == "" {
				r.RowID = id
			}
			r.BookIDs, r.Title = []string{r.RowID}, b.Title
			return smHeld(r, hcSkipCovered, "Audiobookshelf lists "+id+", which has audio"), nil
		}
		c.secs = hcSeconds(mcOnDiskRuntime(b, files))
		c.everSecs = max(c.secs, hcSeconds(database.ComputeBookRuntime(b, files)))
		longest = max(longest, c.everSecs)
		copies = append(copies, c)
	}

	var hidden, whole []*hcCopy
	var dead, short []string
	for _, c := range copies {
		switch {
		case c.listed:
			dead = append(dead, c.book.ID)
		case len(c.present) > 0:
			hidden = append(hidden, c)
			if why, _ := hcLengthProblem(c, longest); why != "" {
				short = append(short, why)
			} else {
				whole = append(whole, c)
			}
		}
	}
	name := func(c *hcCopy) {
		if rowID == "" {
			r.RowID = c.book.ID
		}
		r.Title, r.BookIDs = c.book.Title, mcUnique([]string{r.RowID, c.book.ID})
	}
	if len(hidden) == 0 {
		if r.RowID == "" {
			r.RowID = ids[0]
		}
		r.BookIDs = []string{r.RowID}
		return smHeld(r, hcSkipNoHiddenAudio, "no unlisted copy has a file that is not marked missing"), nil
	}
	name(hidden[0])
	if len(dead) > 0 {
		r.Class = hcClassDeadListed
		r.Current["listed_without_audio"] = strings.Join(dead, ", ")
	}
	r.Current["hidden_copies"] = strconv.Itoa(len(hidden))
	if len(ids) > hcMaxCluster {
		return smHeld(r, hcSkipTooMany, fmt.Sprintf("%d books are linked to each other by marks, version groups or titles, too many to be one book", len(ids))), nil
	}
	if len(whole) == 0 {
		return smHeld(r, hcSkipLength, strings.Join(short, "; ")), nil
	}

	// Rank as if no copy were marked: the marks are what is wrong here.
	members := make([]versionprimary.Member, 0, len(whole))
	byID := map[string]*hcCopy{}
	for _, c := range whole {
		sig, err := loader.Load(ctx, c.book, true)
		if err != nil {
			return r, err
		}
		unmarked := *c.book
		unmarked.MergedIntoBookID = nil
		members = append(members, versionprimary.Member{Book: &unmarked, Signals: sig})
		byID[c.book.ID] = c
	}
	d := versionprimary.Elect(members)
	if d.WinnerID == "" || d.Kind == versionprimary.DecisionHeld {
		if best, ok := versionprimary.BestLive(members); ok {
			name(byID[best.BookID])
			r.Current["best_copy"], r.Current["best_copy_state"] = best.BookID, best.LibraryState
			r.Current["best_copy_problem"] = best.Ineligible
		}
		return smHeld(r, hcSkipNotOrganized, "the best hidden copy cannot be listed as it is: "+d.Reason), nil
	}

	win := byID[d.WinnerID]
	name(win)
	r.Current["library_state"] = mcDeref(win.book.LibraryState)
	r.Current["files_present"] = strconv.Itoa(len(win.present))
	r.Current["runtime_seconds"] = strconv.Itoa(win.secs)
	r.Current["primary"] = storedPrimaryFlag(win.book.IsPrimaryVersion)
	mark := mcDeref(win.book.MergedIntoBookID)
	if mark != "" {
		r.Current[staleMergeMarkField] = mark
	}

	if why := hcListedElsewhere(win, listed); why != "" {
		return smHeld(r, hcSkipOtherTitle, why), nil
	}

	// The winner's group is what a write touches, so it is what the framework's
	// guards (iTunes, owner-manual) run over. The other linked books are only
	// read: a copy under books/itunes elsewhere does not hold the row.
	g := &vgRepairGroupReport{GroupID: mcDeref(win.book.VersionGroupID), planned: []database.Book{*win.book}}
	g.Kind, g.WinnerID = versionprimary.DecisionElect, win.book.ID
	if mark != "" {
		g.Kind, g.RevivedID, g.RevivedFrom = vgDecisionRevive, win.book.ID, mark
	}
	if g.GroupID != "" {
		ms, err := store.GetBooksByVersionGroup(g.GroupID)
		if err != nil {
			return r, fmt.Errorf("read version group %s: %w", g.GroupID, err)
		}
		g.planned = ms
	}
	inGroup := map[string]bool{}
	for i := range g.planned {
		m := &g.planned[i]
		inGroup[m.ID] = true
		if m.IsSoftDeleted() {
			continue
		}
		r.BookIDs = append(r.BookIDs, m.ID)
		if m.ID != win.book.ID && storedPrimaryFlag(m.IsPrimaryVersion) != "false" {
			g.DemotedIDs = append(g.DemotedIDs, m.ID)
		}
	}
	sort.Strings(g.DemotedIDs)
	r.BookIDs = mcUnique(r.BookIDs)
	if slices.ContainsFunc(dead, func(id string) bool { return !inGroup[id] }) {
		r.Flags = append(r.Flags, hcFlagDeadElsewhere)
	}
	if err := smNoteSyncRedirect(store, &r); err != nil {
		return r, err
	}

	after := *win.book
	yes := true
	after.IsPrimaryVersion, after.MergedIntoBookID = &yes, nil
	if !filter.Matches(&after) {
		return smHeld(r, hcSkipQuarantined, "book "+win.book.ID+" would still not be listed as the main version"), nil
	}
	held, err := database.RetiredRowsHeldFor(store, win.book.ID)
	if err != nil {
		return r, fmt.Errorf("read the retired file records of %s: %w", win.book.ID, err)
	}
	if held > 0 {
		return smHeld(r, hcSkipShell, fmt.Sprintf("%d of this book's file records were moved onto another book, so its merge did happen", held)), nil
	}
	if why := audioguard.NotOnDisk(win.book, win.present); why != "" {
		return smHeld(r, hcSkipNotOnDisk, why), nil
	}

	if _, known := hcLengthProblem(win, longest); known {
		r.Evidence = append(r.Evidence, fmt.Sprintf("%d seconds of audio, the length the book is known to have", win.secs))
	} else {
		r.Risk = repairs.RiskReview
		r.Evidence = append(r.Evidence, "nothing on record says how long the whole book is, so its length was not compared")
	}
	if win.secs > 0 && longest*hcMinPermille > win.secs*1000 {
		r.Risk = repairs.RiskReview
		r.Flags = append(r.Flags, hcFlagLongerRecorded)
		r.Evidence = append(r.Evidence, fmt.Sprintf("another copy has or had %d seconds", longest))
	}
	r.Evidence = append(r.Evidence, fmt.Sprintf("%d file(s) on disk at their recorded size", len(win.present)))
	r.Reason = "Audiobookshelf lists no copy of this book"
	if len(dead) > 0 {
		r.Reason = "the copy Audiobookshelf lists has no audio (" + strings.Join(dead, ", ") + ")"
	}
	r.Reason += "; this copy is whole and in the library"
	r.Proposed = map[string]string{"primary": "true"}
	if mark != "" {
		r.Proposed[staleMergeMarkField] = ""
	}
	if len(g.DemotedIDs) > 0 {
		r.Proposed["demote"] = strings.Join(g.DemotedIDs, ", ")
	}
	// The group's columns are what the write compares, so they are in the
	// fingerprint with the displayed facts.
	r.Current["group_check"] = vgFingerprint(g)
	r.Fingerprint = smFingerprint(&r)
	r.Detail = g
	return r, nil
}
