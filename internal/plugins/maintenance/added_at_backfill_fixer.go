// file: internal/plugins/maintenance/added_at_backfill_fixer.go
// guid: 9c3e5a71-2f4b-4d86-b1e0-7a58c2d94f13

package maintenance

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
)

// addedAtBackfillFixerID is the Repairs-lane id of the added-at backfill.
const addedAtBackfillFixerID = "maintenance.added-at-from-source"

// addedAtField is the history / journal name of Book.AddedAt.
const addedAtField = "added_at"

// Skip kinds of an added-at row.
const (
	aaSkipGone        = "gone"
	aaSkipRetired     = "retired"
	aaSkipAlreadySet  = "already_set"
	aaSkipNoSource    = "no_source"
	aaSkipAmbiguous   = "ambiguous_source"
	aaSkipNotEarlier  = "source_not_earlier"
	aaSkipManualBSG   = "skipped_owner_manual_bsg"
	aaSkipChainBroken = "source_chain_unreadable"
	// aaSkipNotACopy: the row's import record is at another path, so it was
	// created elsewhere and moved here (an original organized in place), not
	// minted by copy-organize. Its created_at is already its added time.
	aaSkipNotACopy = "not_a_copy"
)

// Link bases: how a copy's source was found.
const (
	// aaBasisJournal: the copy's book_create journal row names its source
	// ("version_of:<id>"), written by CreateOrganizedVersion when the organize
	// ran under an operation.
	aaBasisJournal = "journal"
	// aaBasisPath: the copy's "organize" path-change row records the path it
	// was organized FROM, and exactly one other member of its version group
	// is at that path.
	aaBasisPath = "path"
	// aaBasisGroup: neither row exists, and the version group holds exactly
	// one organized_source member created before the copy. Weaker than the
	// two above, so the row is Risk "review" and flagged.
	aaBasisGroup = "group"
)

// aaClassCopy is the class of every row: an organize copy.
const aaClassCopy = "organize_copy"

// aaFlagGroupFallback flags a row whose source was found by aaBasisGroup.
const aaFlagGroupFallback = "group_fallback"

// aaMaxChain bounds the copy-of-a-copy walk. A real chain is two or three
// rows; the bound only stops a cycle the visited set somehow missed.
const aaMaxChain = 16

// addedAtBackfillFixer carries the source row's added time onto the organize
// copies made before copy-organize did so itself (2026-12-02).
//
// WHY. Copy-organize (organizer.CreateOrganizedVersion) mints a new primary
// row for the organized copy, stamped created_at = now, and demotes the
// original to organized_source. Every "added" surface read created_at, so each
// organize batch put books the user added long ago at the top of AudioBooth's
// Recently Added shelf (2026-12-01: eight chapter-fragment rows from one
// batch). Copy-organize now sets the copy's AddedAt from its source
// (database.InheritedAddedAt); this repairs the copies that already exist.
//
// A row is a live organize copy (library_state organized, in a version group,
// AddedAt unset). Its source is found, strongest first, through the copy's
// book_create journal row, its "organize" path-change row, or -- only when
// the group holds exactly one organized_source member older than the copy and
// no other unrecorded copy that member could have made -- that member. A row
// whose import record is at another path was created elsewhere and moved (an
// original organized in place): it is not a copy, and it is listed held as
// not_a_copy so the count is visible. A copy of a copy is followed to the
// first row that carries its
// own added time. The proposed AddedAt is that row's EffectiveAddedAt, and only
// when it is strictly earlier than the copy's own date: the backfill never
// makes a book look newer.
//
// Held, never written: a copy whose source cannot be found (no_source) or is
// one of several candidates (ambiguous_source: a version group can also hold a
// separately downloaded copy, and guessing the oldest would date a new download
// to the old one); a source not earlier than the copy; Battlestar Galactica
// (skipped_owner_manual_bsg, the owner applies it by hand like Doctor Who). The
// framework guard holds Doctor Who / Big Finish / Torchwood over every book of
// the row (the copy and its source chain).
//
// Apply writes one field, AddedAt, through the Writer (compare-and-set on "still
// unset"), journaled as metadata_update, so "undo last apply" and the op revert
// both clear it again. No book_file row and no file is touched.
type addedAtBackfillFixer struct{ p *Plugin }

func newAddedAtBackfillFixer(p *Plugin) *addedAtBackfillFixer {
	return &addedAtBackfillFixer{p: p}
}

var _ repairs.Fixer = (*addedAtBackfillFixer)(nil)

func (f *addedAtBackfillFixer) ID() string    { return addedAtBackfillFixerID }
func (f *addedAtBackfillFixer) Title() string { return "Fix the date added on organized copies" }
func (f *addedAtBackfillFixer) Description() string {
	return "Organizing a book by copying it made a new row dated the day of the organize, so books added long ago " +
		"showed up as Recently Added in the app (and sorted as new under Date added). New organizes keep the " +
		"original date; this repairs the copies made before. Each organized copy is matched to the row it was " +
		"copied from (its organize record, else its organize path, else the group's only source row) and gets that " +
		"row's date added. It only ever moves a date earlier, changes no other field and no file, and is undoable. " +
		"Copies whose source is missing or ambiguous are listed held; Doctor Who, Big Finish, Torchwood and " +
		"Battlestar Galactica are left for the owner. Run the trial, apply a sample of about 20 rows, check them " +
		"in the app, then apply the rest."
}

// Meta implements repairs.Fixer.
func (f *addedAtBackfillFixer) Meta() repairs.Meta {
	return repairs.Meta{
		Group:   repairs.GroupVersions,
		Rank:    4,
		Summary: "Gives organized copies the date their book was added, so they stop showing as new.",
	}
}

// ITunesDatabaseOnly: the apply writes one database field of the book row and
// no file.
func (f *addedAtBackfillFixer) ITunesDatabaseOnly() bool { return true }

// aaReader is what one row's decision reads. Plan serves the books from one
// whole-library read; Replan reads them fresh. The organize records come
// from journal (aaJournal), never from hist.GetBookChanges directly.
type aaReader struct {
	book    func(id string) (*database.BookCore, error)
	members func(groupID string) ([]database.BookCore, error)
	series  func(id int) string
	hist    FragmentRepairReader
	journal *aaJournal
}

// aaJournalCheckEvery is how many journal rows the one-pass read decodes
// between cancellation checks.
const aaJournalCheckEvery = 20000

// aaJournal serves the organize records (book_create rows of field
// organized_version) aaSourceOf reads, for any book.
//
// WHY. A row reads the journal of the copy, of every hop of its source chain
// and of every rival in its group. On a PebbleStore whose opchange_by_book
// index is not trusted yet (pebble_store_operations.go GetBookChanges), each
// of those GetBookChanges calls is a full scan of the journal, and Plan fans
// them over titleRepairWorkers() workers: thousands of full scans. So, as
// the fragment fixer's loadJournal does, an untrusted index is replaced by ONE
// ScanOperationChanges pass that keeps only the organize records (a small
// set: one row per organize copy ever made). A trusted index keeps the point
// reads. The decision latches: once a pass has run (or the index has been
// seen untrusted) every later read is served from the pass, so the reads of
// one Plan or one apply run never mix two views.
//
// Inside an apply run the view is shared by every row's Replan (BeginApply),
// so an untrusted index costs one pass per run, not one per row. The pass can
// then be older than a row's re-check, and that is safe: organize records are
// only ever appended (a copy's record is written when the copy is created,
// before any plan could list it), so a record the pass lacks belongs to a
// copy created after the pass. Such a copy reads as unrecorded, which can
// only add a rival (hold the row) or change the row's fingerprint
// (changed_since_plan); it can never let a write through that a fresh read
// would refuse.
type aaJournal struct {
	ctx     context.Context
	hist    FragmentRepairReader
	scanner opChangeScanner // nil when the store cannot scan

	latched atomic.Bool
	once    sync.Once
	byBook  map[string][]*database.OperationChange
	err     error
}

func newAAJournal(ctx context.Context, hist FragmentRepairReader) *aaJournal {
	j := &aaJournal{ctx: ctx, hist: hist}
	if sc, ok := database.AsCapability[opChangeScanner](hist); ok {
		j.scanner = sc
	}
	return j
}

// usePass reports whether reads come from the one-pass view: the store can
// scan, and the pass already ran or the index is not usable now.
func (j *aaJournal) usePass() bool {
	if j.scanner == nil {
		return false
	}
	if j.latched.Load() || !indexStillUsable(j.hist) {
		j.latched.Store(true)
		return true
	}
	return false
}

// prime runs the pass now when reads will need it, so Plan fails on a
// journal it cannot read instead of holding every row as an error.
func (j *aaJournal) prime() error {
	if !j.usePass() {
		return nil
	}
	j.once.Do(j.scan)
	return j.err
}

func (j *aaJournal) scan() {
	byBook := map[string][]*database.OperationChange{}
	n := 0
	j.err = j.scanner.ScanOperationChanges(func(c *database.OperationChange) error {
		if n++; n%aaJournalCheckEvery == 0 {
			if err := j.ctx.Err(); err != nil {
				return err
			}
		}
		if aaIsOrganizeRecord(c) {
			byBook[c.BookID] = append(byBook[c.BookID], c)
		}
		return nil
	})
	if j.err != nil {
		j.err = fmt.Errorf("scan the change journal: %w", j.err)
		return
	}
	j.byBook = byBook
}

// organizeRecords returns bookID's organize records.
func (j *aaJournal) organizeRecords(bookID string) ([]*database.OperationChange, error) {
	if j.usePass() {
		j.once.Do(j.scan)
		if j.err != nil {
			return nil, j.err
		}
		return j.byBook[bookID], nil
	}
	changes, err := j.hist.GetBookChanges(bookID)
	if err != nil {
		return nil, err
	}
	var out []*database.OperationChange
	for _, c := range changes {
		if aaIsOrganizeRecord(c) {
			out = append(out, c)
		}
	}
	return out, nil
}

// aaIsOrganizeRecord reports whether c is the book_create row
// CreateOrganizedVersion journals for a copy ("version_of:<source id> ...").
func aaIsOrganizeRecord(c *database.OperationChange) bool {
	return c != nil && c.ChangeType == "book_create" && c.FieldName == "organized_version"
}

// aaSessionKey carries the apply run's *aaJournal (BeginApply).
type aaSessionKey struct{}

// aaLink is one hop of a copy's source chain.
type aaLink struct {
	from, to string
	basis    string
}

// aaSourceOf finds the row copy was organized from by the strong links only
// (journal, then path). "" when neither names one.
func aaSourceOf(r aaReader, copy *database.BookCore) (string, string, error) {
	changes, err := r.journal.organizeRecords(copy.ID)
	if err != nil {
		return "", "", fmt.Errorf("read the change journal of %s: %w", copy.ID, err)
	}
	for _, c := range changes {
		rest, ok := strings.CutPrefix(c.NewValue, "version_of:")
		if !ok {
			continue
		}
		if src, _, _ := strings.Cut(rest, " "); src != "" && src != copy.ID {
			return src, aaBasisJournal, nil
		}
	}
	paths, err := r.hist.GetBookPathHistory(copy.ID)
	if err != nil {
		return "", "", fmt.Errorf("read the path history of %s: %w", copy.ID, err)
	}
	if copy.VersionGroupID == nil || *copy.VersionGroupID == "" {
		return "", "", nil
	}
	var from []string
	for _, pc := range paths {
		if pc.ChangeType == "organize" && pc.OldPath != "" {
			from = append(from, pc.OldPath)
		}
	}
	if len(from) == 0 {
		return "", "", nil
	}
	members, err := r.members(*copy.VersionGroupID)
	if err != nil {
		return "", "", fmt.Errorf("read version group %s: %w", *copy.VersionGroupID, err)
	}
	var hit []string
	for i := range members {
		if members[i].ID != copy.ID && slices.Contains(from, members[i].FilePath) {
			hit = append(hit, members[i].ID)
		}
	}
	if len(hit) == 1 {
		return hit[0], aaBasisPath, nil
	}
	return "", "", nil
}

// aaImportedElsewhere reports whether the row's path history has an "import"
// record (CreateBook writes one with the path the row was created at) and none
// of them is at the row's current path. Copy-organize creates the copy AT its
// organized path, so such a row was created somewhere else and moved: an
// original organized in place (ReOrganizeInPlace records no path change), not
// a copy, and its created_at is its added time. A row with no import record
// at all (created before CreateBook wrote one) cannot be told either way.
func aaImportedElsewhere(paths []database.BookPathChange, filePath string) bool {
	imported := false
	for _, pc := range paths {
		if pc.ChangeType != "import" {
			continue
		}
		if pc.NewPath == filePath {
			return false
		}
		imported = true
	}
	return imported
}

// aaUnlinked reports whether b has no strong source link and was not imported
// elsewhere: a row that could only be dated by the group fallback.
func aaUnlinked(r aaReader, b *database.BookCore) (bool, error) {
	src, _, err := aaSourceOf(r, b)
	if err != nil || src != "" {
		return false, err
	}
	paths, err := r.hist.GetBookPathHistory(b.ID)
	if err != nil {
		return false, fmt.Errorf("read the path history of %s: %w", b.ID, err)
	}
	return !aaImportedElsewhere(paths, b.FilePath), nil
}

// aaDecision is what Apply writes for one row.
type aaDecision struct {
	bookID string
	to     time.Time
}

// aaRow decides one copy's row.
func aaRow(r aaReader, copy *database.BookCore) repairs.Row {
	row := repairs.Row{RowID: copy.ID, BookIDs: []string{copy.ID}, Title: copy.Title, Risk: repairs.RiskLow, Class: aaClassCopy,
		Current: map[string]string{"created_at": aaTime(copy.CreatedAt), "added": aaTime(copy.EffectiveAddedAt())}}
	var fp []string
	fp = append(fp, copy.ID, aaTime(copy.CreatedAt), aaTime(copy.AddedAt), aaStr(copy.LibraryState), aaStr(copy.VersionGroupID))
	skip := func(kind, why string) repairs.Row {
		row.Skipped, row.SkipReason, row.Reason = kind, why, why
		row.Fingerprint = aaFingerprint(row, fp)
		return row
	}
	if copy.AddedAt != nil {
		return skip(aaSkipAlreadySet, "the copy already carries its date added")
	}
	if what := aaBSG(r, copy); what != "" {
		return skip(aaSkipManualBSG, "Battlestar Galactica ("+what+") is applied by hand by the owner")
	}

	// The first hop may fall back to the group; later hops follow strong links only.
	src, basis, err := aaSourceOf(r, copy)
	if err != nil {
		row.Risk = repairs.RiskReview
		return skip("error", err.Error())
	}
	if src == "" {
		paths, perr := r.hist.GetBookPathHistory(copy.ID)
		if perr != nil {
			row.Risk = repairs.RiskReview
			return skip("error", perr.Error())
		}
		if aaImportedElsewhere(paths, copy.FilePath) {
			// Listed held under its own kind, never dropped: the owner sees
			// how many organized rows were judged originals, and why.
			return skip(aaSkipNotACopy, "the book was imported at another path and moved here (organized in place), so it is "+
				"not a copy and its created_at is already when it was added")
		}
		members, merr := r.members(*copy.VersionGroupID)
		if merr != nil {
			row.Risk = repairs.RiskReview
			return skip("error", merr.Error())
		}
		var cands []string
		for i := range members {
			m := &members[i]
			if m.ID == copy.ID || m.LibraryState == nil || *m.LibraryState != "organized_source" {
				continue
			}
			if mt, ct := m.CreatedAt, copy.CreatedAt; mt == nil || ct == nil || !mt.Before(*ct) {
				continue
			}
			cands = append(cands, m.ID)
		}
		slices.Sort(cands)
		fp = append(fp, "group:"+strings.Join(cands, ","))
		switch len(cands) {
		case 0:
			return skip(aaSkipNoSource, "no row of the version group is recorded as the one this copy was organized from")
		case 1:
			src, basis = cands[0], aaBasisGroup
		default:
			row.Current["candidate_sources"] = strings.Join(cands, ",")
			return skip(aaSkipAmbiguous, fmt.Sprintf("%d rows of the version group could be the source and nothing records which one was", len(cands)))
		}
		// The one source pairs with ONE copy. Another unlinked organized row
		// of the group made after it could equally be that copy (a separately
		// downloaded copy hash-matched into the group looks the same), so
		// neither is dated.
		var srcCreated *time.Time
		for i := range members {
			if members[i].ID == src {
				srcCreated = members[i].CreatedAt
			}
		}
		var rivals []string
		for i := range members {
			m := &members[i]
			if m.ID == copy.ID || !aaCandidate(m) || m.CreatedAt == nil || srcCreated == nil || !srcCreated.Before(*m.CreatedAt) {
				continue
			}
			unlinked, uerr := aaUnlinked(r, m)
			if uerr != nil {
				row.Risk = repairs.RiskReview
				return skip("error", uerr.Error())
			}
			if unlinked {
				rivals = append(rivals, m.ID)
			}
		}
		slices.Sort(rivals)
		fp = append(fp, "rivals:"+strings.Join(rivals, ","))
		if len(rivals) > 0 {
			row.Current["other_copies"] = strings.Join(rivals, ",")
			return skip(aaSkipAmbiguous, fmt.Sprintf("the group's one source could be the source of %d other unrecorded copies as well; nothing records which copy it made", len(rivals)))
		}
	}

	// Walk the chain: a source that is itself an organize copy with no date of
	// its own is followed to the row it came from.
	links := []aaLink{{from: copy.ID, to: src, basis: basis}}
	seen := map[string]bool{copy.ID: true}
	var root *database.BookCore
	for hop := 0; ; hop++ {
		if hop >= aaMaxChain || seen[src] {
			row.Risk = repairs.RiskReview
			return skip(aaSkipChainBroken, "the source chain loops or is too long")
		}
		seen[src] = true
		b, berr := r.book(src)
		if berr != nil {
			row.Risk = repairs.RiskReview
			return skip(aaSkipChainBroken, fmt.Sprintf("read source %s: %v", src, berr))
		}
		if b == nil {
			return skip(aaSkipNoSource, "the source row "+src+" no longer exists")
		}
		row.BookIDs = append(row.BookIDs, b.ID)
		fp = append(fp, b.ID, aaTime(b.CreatedAt), aaTime(b.AddedAt))
		if what := aaBSG(r, b); what != "" {
			return skip(aaSkipManualBSG, "Battlestar Galactica ("+what+") is applied by hand by the owner")
		}
		if b.AddedAt != nil {
			root = b
			break
		}
		next, nbasis, nerr := aaSourceOf(r, b)
		if nerr != nil {
			row.Risk = repairs.RiskReview
			return skip(aaSkipChainBroken, nerr.Error())
		}
		if next == "" {
			root = b
			break
		}
		links = append(links, aaLink{from: b.ID, to: next, basis: nbasis})
		src = next
	}
	for _, l := range links {
		fp = append(fp, l.from+">"+l.to+":"+l.basis)
	}

	added := root.EffectiveAddedAt()
	if added == nil {
		return skip(aaSkipNoSource, "the source row "+root.ID+" has no date")
	}
	row.Current["source"] = root.ID
	row.Proposed = map[string]string{"added_at": added.UTC().Format(time.RFC3339)}
	own := copy.EffectiveAddedAt()
	if own != nil && !added.Before(*own) {
		return skip(aaSkipNotEarlier, "the source's date added is not earlier than the copy's own date")
	}
	if links[0].basis == aaBasisGroup {
		row.Risk = repairs.RiskReview
		row.Flags = []string{aaFlagGroupFallback}
	}
	row.Reason = fmt.Sprintf("organized copy of a book added %s; listed as added %s", added.UTC().Format("2006-01-02"), aaDay(own))
	for _, l := range links {
		row.Evidence = append(row.Evidence, fmt.Sprintf("%s was organized from %s (%s)", l.from, l.to, aaBasisWords(l.basis)))
	}
	row.Evidence = append(row.Evidence, fmt.Sprintf("%s was added %s", root.ID, added.UTC().Format(time.RFC3339)))
	row.Detail = &aaDecision{bookID: copy.ID, to: *added}
	row.Fingerprint = aaFingerprint(row, fp)
	return row
}

func aaBasisWords(basis string) string {
	switch basis {
	case aaBasisJournal:
		return "its organize record names it"
	case aaBasisPath:
		return "it was organized from that row's path"
	case aaBasisGroup:
		return "the only older source row of its version group"
	}
	return basis
}

// aaBSG names what marks the book as Battlestar Galactica ("" = nothing).
// internal/franchise (the shared owner-manual rule) names Doctor Who, Big
// Finish and Torchwood; the owner also applies Battlestar Galactica by hand,
// and that is held here, for this fixer only, rather than widened into the
// shared rule every bulk operation reads.
func aaBSG(r aaReader, b *database.BookCore) string {
	check := []struct{ what, v string }{
		{"title", b.Title}, {"path", b.FilePath}, {"transcribed title", aaStr(b.TranscribedTitle)},
	}
	if b.SeriesID != nil && r.series != nil {
		check = append(check, struct{ what, v string }{"series", r.series(*b.SeriesID)})
	}
	for _, c := range check {
		if strings.Contains(strings.ToLower(c.v), "battlestar") {
			return c.what
		}
	}
	return ""
}

func aaTime(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func aaDay(t *time.Time) string {
	if t == nil {
		return "(no date)"
	}
	return t.UTC().Format("2006-01-02")
}

func aaStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func aaFingerprint(r repairs.Row, parts []string) string {
	sum := sha256.Sum256([]byte(r.RowID + "\n" + r.Class + "\n" + r.Skipped + "\n" + strings.Join(parts, "\n")))
	return hex.EncodeToString(sum[:])[:32]
}

// aaCandidate reports whether a book is a row of the plan: a live organized
// row in a version group with no date added of its own.
func aaCandidate(b *database.BookCore) bool {
	return !b.IsRetired() && b.LibraryState != nil && *b.LibraryState == "organized" &&
		b.VersionGroupID != nil && *b.VersionGroupID != "" && b.AddedAt == nil
}

// Plan lists every live organize copy with no date added. It is the dry run:
// nothing is written.
func (f *addedAtBackfillFixer) Plan(ctx context.Context, _ json.RawMessage, rep repairs.Reporter) ([]repairs.Row, error) {
	st := f.p.fixerStores(ctx)
	if st == nil {
		return nil, fmt.Errorf("database not initialized")
	}
	store, hist := st.OpsStore(), st.FragmentRepairReader()
	if store == nil || hist == nil {
		return nil, fmt.Errorf("database not initialized")
	}
	all, err := store.GetAllBooksCore(0, 0)
	if err != nil {
		return nil, fmt.Errorf("GetAllBooksCore: %w", err)
	}
	seriesRows, err := store.GetAllSeries()
	if err != nil {
		return nil, fmt.Errorf("GetAllSeries: %w", err)
	}
	seriesName := make(map[int]string, len(seriesRows))
	for i := range seriesRows {
		seriesName[seriesRows[i].ID] = seriesRows[i].Name
	}
	byID := make(map[string]*database.BookCore, len(all))
	groups := map[string][]database.BookCore{}
	var cands []*database.BookCore
	for i := range all {
		b := &all[i]
		byID[b.ID] = b
		if b.VersionGroupID != nil && *b.VersionGroupID != "" {
			groups[*b.VersionGroupID] = append(groups[*b.VersionGroupID], *b)
		}
		if aaCandidate(b) {
			cands = append(cands, b)
		}
	}
	// Read-only maps from here on: the workers share them without a lock.
	r := aaReader{
		book:    func(id string) (*database.BookCore, error) { return byID[id], nil },
		members: func(gid string) ([]database.BookCore, error) { return groups[gid], nil },
		series:  func(id int) string { return seriesName[id] },
		hist:    hist,
		journal: newAAJournal(ctx, hist),
	}
	if len(cands) > 0 {
		if err := r.journal.prime(); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, err
		}
	}
	rows := make([]repairs.Row, len(cands))
	var done atomic.Int64
	// Each worker reads one copy's path history (point reads) and organize
	// records (aaJournal) and writes only rows[i].
	runErr := taskkit.RunItems(ctx, rep, indexesOf(len(cands)), func(_ context.Context, i int) error {
		defer done.Add(1)
		rows[i] = aaRow(r, cands[i])
		return nil
	}, taskkit.ItemsOptions{
		Concurrency: titleRepairWorkers(),
		ErrMode:     taskkit.ErrModeCollect,
		// Label runs inside the workers: it reads only the atomic.
		Label: func(_, total int) string { return fmt.Sprintf("Added-at backfill %d/%d", done.Load(), total) },
	})
	if runErr != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return rows, nil
}

var _ repairs.ApplyScoped = (*addedAtBackfillFixer)(nil)

// BeginApply implements repairs.ApplyScoped: every Replan of the run shares
// one aaJournal, so an untrusted opchange_by_book index costs one journal
// pass per run rather than one per row (see aaJournal for why that is safe).
func (f *addedAtBackfillFixer) BeginApply(ctx context.Context, _ bool) (context.Context, func()) {
	st := f.p.fixerStores(ctx)
	if st == nil {
		return ctx, func() {}
	}
	hist := st.FragmentRepairReader()
	if hist == nil {
		return ctx, func() {}
	}
	return context.WithValue(ctx, aaSessionKey{}, newAAJournal(ctx, hist)), func() {}
}

// aaJournalFor is the apply run's journal view, or a fresh one outside a run.
func aaJournalFor(ctx context.Context, hist FragmentRepairReader) *aaJournal {
	if j, ok := ctx.Value(aaSessionKey{}).(*aaJournal); ok && j != nil {
		return j
	}
	return newAAJournal(ctx, hist)
}

// Replan reads the copy, its group and its source chain again.
func (f *addedAtBackfillFixer) Replan(ctx context.Context, _ json.RawMessage, planned repairs.Row, _ repairs.Reporter) (repairs.Row, error) {
	st := f.p.fixerStores(ctx)
	if st == nil {
		return repairs.Row{}, fmt.Errorf("database not initialized")
	}
	store, hist := st.OpsStore(), st.FragmentRepairReader()
	if store == nil || hist == nil {
		return repairs.Row{}, fmt.Errorf("database not initialized")
	}
	held := func(kind, why, title string) repairs.Row {
		r := repairs.Row{RowID: planned.RowID, BookIDs: []string{planned.RowID}, Title: title, Class: aaClassCopy,
			Skipped: kind, SkipReason: why, Reason: why, Risk: repairs.RiskLow}
		r.Fingerprint = aaFingerprint(r, nil)
		return r
	}
	b, err := store.GetBookByID(planned.RowID)
	if err != nil {
		return repairs.Row{}, fmt.Errorf("read book %s: %w", planned.RowID, err)
	}
	if b == nil {
		return held(aaSkipGone, "the book no longer exists", planned.Title), nil
	}
	core := b.Core()
	if core.IsRetired() {
		return held(aaSkipRetired, "the book was moved to the trash or merged into another book", b.Title), nil
	}
	r := aaReader{
		book: func(id string) (*database.BookCore, error) {
			x, err := store.GetBookByID(id)
			if err != nil || x == nil {
				return nil, err
			}
			c := x.Core()
			return &c, nil
		},
		members: func(gid string) ([]database.BookCore, error) {
			ms, err := store.GetBooksByVersionGroup(gid)
			if err != nil {
				return nil, err
			}
			out := make([]database.BookCore, len(ms))
			for i := range ms {
				out[i] = ms[i].Core()
			}
			return out, nil
		},
		// One point read per series a chain names, not the whole series
		// table per row. A failed read names nothing, as Plan's map does for
		// a missing id; the Doctor Who guard reads series on its own.
		series: func(id int) string {
			s, err := store.GetSeriesByID(id)
			if err != nil || s == nil {
				return ""
			}
			return s.Name
		},
		hist:    hist,
		journal: aaJournalFor(ctx, hist),
	}
	if !aaCandidate(&core) {
		if core.AddedAt != nil {
			return aaRow(r, &core), nil // already_set, with the same fingerprint inputs
		}
		return held(aaSkipNoSource, "the book is no longer a live organized copy in a version group", b.Title), nil
	}
	return aaRow(r, &core), nil
}

// Writes implements repairs.Fixer: Journal (operations) beside Modify.
func (f *addedAtBackfillFixer) Writes() []bookres.Resource {
	return []bookres.Resource{bookres.Operations}
}

// Apply sets the copy's AddedAt, a compare-and-set on "still unset". The
// metadata-history row Writer.Modify writes is what "undo last apply"
// restores; the op journal row below is what the op revert restores.
func (f *addedAtBackfillFixer) Apply(_ context.Context, w *repairs.Writer, fresh repairs.Row) error {
	d, ok := fresh.Detail.(*aaDecision)
	if !ok || d == nil {
		return fmt.Errorf("%s: row %s carries no decision", addedAtBackfillFixerID, fresh.RowID)
	}
	var oldV, newV string
	changed, err := w.ModifyLive(d.bookID, func(b *database.Book) error {
		if b.AddedAt != nil {
			return fmt.Errorf("%w: book %s already carries a date added", repairs.ErrChangedSincePlan, d.bookID)
		}
		var rerr error
		if oldV, rerr = database.RenderBookField(b, addedAtField); rerr != nil {
			return rerr
		}
		// UTC, so the journaled NewValue and the stored value render the
		// same (the revert's compare-and-set compares them as text) whatever
		// zone the source's time was stored in.
		to := d.to.UTC()
		b.AddedAt = &to
		newV, rerr = database.RenderBookField(b, addedAtField)
		return rerr
	})
	if err != nil {
		return err
	}
	if !slices.Contains(changed, addedAtField) {
		return errors.New("book " + d.bookID + ": the write committed but recorded no added_at change")
	}
	if jerr := w.Journal(d.bookID, "metadata_update", addedAtField, oldV, newV); jerr != nil {
		return fmt.Errorf("%w: book %s dated but not journaled: %w", repairs.ErrPartiallyApplied, d.bookID, jerr)
	}
	return nil
}
