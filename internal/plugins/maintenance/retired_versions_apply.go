// file: internal/plugins/maintenance/retired_versions_apply.go
// guid: 5e8a2c71-3b94-4d06-a1f7-92c06d3e8b15

package maintenance

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/falkcorp/mediacore/tasks"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/decisions"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
)

// The Apply of the retired-versions fixer (retire plan sections 5 and 8; PR 7
// of 9, behind retire_versions_apply_enabled).
//
// WHAT ONE ROW DOES. A row is one trashed book (the shell) and the live book it
// lost to (the holder). Under the global merge lock, after a full re-check, it:
//
//  1. journals the decision (repair_plan_record, on the holder);
//  2. mints the retired book version on the holder (book_version_create);
//  3. retires every live book_file row of the shell onto the holder in ONE
//     atomic batch (RetireBookFiles), journaling one book_file_retire row per
//     file first. This is the commit point: before it the shell still owns its
//     rows, after it the shell owns none;
//  4. reassigns the shell's external ids to the holder (external_id_reassign),
//     so iTunes and other reimports resolve to the holder instead of being
//     tombstoned by the later purge;
//  5. sets the shell's merged-into to the holder when it is empty;
//  6. re-homes any retired versions the shell itself holds onto the holder (the
//     chain case), so the later purge finds the shell owning no row.
//
// No book_file row is ever deleted: the rows are re-keyed and flagged.
//
// WHAT THE TASK KIND ALREADY GIVES THIS. The fingerprint check
// (changed_since_plan), the retry_later and partially_applied outcomes, the
// resume of a cut-off run, and the row's book locks: Row.BookIDs is
// {shell, holder}, so two shells retiring into one holder never run at once.
// The merge lock below then serialises the write section across rows, so the
// writer never sees two retires at once; the book locks are what keeps the
// cheaper pre-lock work (Replan) from racing on one holder.
//
// RESUMABILITY. A book whose rows are retired (a retired version names it AND
// holds rows for it) is never retired twice. With nothing left to do it is
// already_retired (skipped): a plan taken after an apply reports it done, and a
// second apply of the same plan settles it not_applicable and writes nothing.
// A run cut off after the commit point but before steps 4 to 6 finished leaves
// a retire_tail_pending book: APPLICABLE in any plan taken afterwards (a fresh
// plan finishes it, with no need for the plan the cut-off run started from) and
// finished by an Apply that writes only the unfinished steps. A re-plan of the
// cut-off run's own planned row returns it under the PLANNED fingerprint. A run
// cut off before the commit point left a plan record and maybe an empty
// version: a RESUME of that same op adopts the empty version (it is the one the
// op's own journal created) rather than minting another, a version holding no
// rows is not a finished retire so it never moves the shell's external ids, and
// the journal dedupes the plan record and the per-row retire records. A later,
// DIFFERENT op never adopts it: that op journals no create for it, so reverting
// the op that made it would delete a version the later op put rows into
// (emptyRetiredVersion); the later op mints its own and the empty one stays.
//
// THE TAIL MOVES ONLY WHAT THE RETIRE PLANNED. The plan record
// (retirePlanRecord) names the external ids the retire was going to move, read
// under the merge lock before its first write. The tail (retire_tail_pending,
// and the tail of an ordinary retire) moves those ids and no others: an id that
// attached to the shell afterwards (an importer or backfill writing a PID onto a
// trashed row) was never judged by the classifier's guards, and a finish that
// skipped them could hand another work's id to the holder. It stays on the
// shell and the row reports it. A retired version whose plan record cannot be
// found moves no id, fail closed, and the row says so.
//
// THE COMBINE LINK. A shell an unreversed combine journal names as absorbed
// (combine_undo_aware) is retired like any other, with that journal's id in
// RetireSpec.CombineJournalID: repairs.Writer.RetireVersion writes the
// merge:combine-retire link before its first change row and carries the id in
// every book_file_retire row, so undoing the combine reverses the retire first
// (plan section 6.5). The id is read from the under-lock re-check, not the
// plan. One journal is linked; a shell NAMED BY MORE THAN ONE unreversed
// journal is held (combine_undo_multi_journal, retry_later), because linking
// one would leave the other combine's undo blind to the retire. The dedup
// auto-merge journals (dedup:automerge:) are not read (todo.d / TODO.md
// TODO-RETIRED-APPLY-PRECONDITIONS item 3), a pre-condition of turning the flag
// on in production.

// retiredVersionSource is BookVersion.Source of a version made by this fixer.
const retiredVersionSource = "retired_book"

// retiredTail is the part of a retire that follows the commit point and is
// still to do for one shell: its external ids not yet on the holder, a
// merged-into still empty, and retired rows the shell holds for other versions
// (the chain case).
type retiredTail struct {
	// externalIDs counts the shell's live external ids that the retire's plan
	// record names (planned and still on the shell); only these are moved.
	externalIDs int
	mergedInto  bool
	chainRows   int
	// unplanned counts live external ids on the shell that the plan record does
	// not name: they are left where they are. noRecord counts the shell's
	// retired versions that hold rows and have no plan record to read, so no
	// external id of the shell is moved on their account.
	unplanned, noRecord int
}

func (t retiredTail) any() bool { return t.externalIDs > 0 || t.mergedInto || t.chainRows > 0 }

// note says what the tail leaves alone, or "".
func (t retiredTail) note() string {
	var parts []string
	if t.unplanned > 0 {
		parts = append(parts, strconv.Itoa(t.unplanned)+" external id(s) not in the retire's plan record are left on the shell")
	}
	if t.noRecord > 0 {
		parts = append(parts, strconv.Itoa(t.noRecord)+" retired version(s) have no plan record, so no external id is moved on their account")
	}
	return strings.Join(parts, "; ")
}

func (t retiredTail) String() string {
	var parts []string
	if t.externalIDs > 0 {
		parts = append(parts, strconv.Itoa(t.externalIDs)+" external id(s)")
	}
	if t.mergedInto {
		parts = append(parts, "the merged-into link")
	}
	if t.chainRows > 0 {
		parts = append(parts, strconv.Itoa(t.chainRows)+" chained retired row(s)")
	}
	return strings.Join(parts, ", ")
}

// retiredDetail is Row.Detail of a row from a Replan or an under-lock re-check:
// what Apply writes from, read fresh. It is never persisted (Row.Detail is not
// serialised), and a Plan never attaches it (retiredRun.detail).
type retiredDetail struct {
	// minAge is the age gate the row was classified with. Apply is handed no
	// params, so its under-lock re-check classifies with this one: a plan run
	// with min_age_days 0 must not go changed_since_plan at 14.
	minAge time.Duration

	shell        database.BookCore
	files        []database.BookFileCore
	targetID     string
	targetMethod string
	category     string
	groupID      string
	// combineJournals are the unreversed combine journals that name the shell
	// as absorbed (combine_undo_aware), sorted; Apply links the retire to the
	// one of them.
	combineJournals []string
	sharedWith      []string
	sharedRows      int
	itunesRows      int

	// done is a book whose rows are already retired (retCatAlreadyRetired or
	// retCatTailPending): holder is where, versionIDs which versions hold them,
	// pending what is unfinished. Apply finishes only the pending tail of such
	// a row.
	done       bool
	holder     string
	versionIDs []string
	pending    retiredTail
	// planned is, for a done row, the external ids (plannedKey) the retire's
	// plan records name: the only ones its tail moves.
	planned map[string]bool
}

// alreadyRetired answers whether shell is a book a finished (or part-finished)
// apply emptied: it owns no live row and a retired version that NAMES it as
// the shell actually holds rows. A version that holds none (a retire cut off
// between creating the version and the commit, or whose rows were purged) does
// not make the shell retired: nothing was moved off it, so it is no holder's
// audio and its external ids must not follow it anywhere.
//
// A retired shell is skipped already_retired once nothing is left to do. If
// the tail of its retire (external ids, merged-into, chained rows) is
// unfinished and the holder is a live book, it is retCatTailPending and
// applicable, so a FRESH plan can finish a retire that was cut off after its
// commit point (not only a re-plan of the row the cut-off run was planned as).
func (r *retiredRun) alreadyRetired(shell database.BookCore) (repairs.Row, bool, error) {
	if r.retired == nil {
		return repairs.Row{}, false, nil
	}
	vs, err := r.retired.GetRetiredVersionsFromBook(shell.ID)
	if err != nil {
		return repairs.Row{}, false, fmt.Errorf("read the retired versions of %s: %w", shell.ID, err)
	}
	if len(vs) == 0 {
		return repairs.Row{}, false, nil
	}
	// Newest first: the holder is where the newest version that holds rows is.
	sort.SliceStable(vs, func(i, j int) bool { return vs[i].CreatedAt.After(vs[j].CreatedAt) })
	heldBy := map[string][]database.BookFile{}
	var holder string
	var heldIDs []string
	var heldVersions []database.BookVersion
	multi := false
	for i := range vs {
		rows, ok := heldBy[vs[i].BookID]
		if !ok {
			if rows, err = r.retired.GetRetiredBookFiles(vs[i].BookID); err != nil {
				return repairs.Row{}, false, fmt.Errorf("read the retired rows %s holds: %w", vs[i].BookID, err)
			}
			heldBy[vs[i].BookID] = rows
		}
		n := 0
		for j := range rows {
			if rows[j].VersionID == vs[i].ID {
				n++
			}
		}
		if n == 0 {
			continue
		}
		heldIDs = append(heldIDs, vs[i].ID)
		heldVersions = append(heldVersions, vs[i])
		if holder == "" {
			holder = vs[i].BookID
		} else if vs[i].BookID != holder {
			multi = true
		}
	}
	if len(heldIDs) == 0 {
		return repairs.Row{}, false, nil
	}
	sort.Strings(heldIDs)
	planned, noRecord, err := r.plannedExternalIDs(shell.ID, heldVersions)
	if err != nil {
		return repairs.Row{}, false, err
	}
	tail, err := r.pendingTail(shell.ID, planned)
	if err != nil {
		return repairs.Row{}, false, err
	}
	tail.noRecord = noRecord
	holderLive, err := r.isLive(holder)
	if err != nil {
		return repairs.Row{}, false, err
	}
	finishable := tail.any() && !multi && holderLive
	class, skipped := retCatTailPending, ""
	why := fmt.Sprintf("its file records are already retired onto %s (%d retired version(s) hold rows); finishing: %s", holder, len(heldIDs), tail.String())
	if !finishable {
		class, skipped = retCatAlreadyRetired, retCatAlreadyRetired
		why = fmt.Sprintf("its file records are already retired onto %s (%d retired version(s) hold rows); nothing to write", holder, len(heldIDs))
		switch {
		case !tail.any():
		case multi:
			why = fmt.Sprintf("its file records are retired onto more than one book (%d versions hold rows); unfinished (%s) and left for the owner", len(heldIDs), tail.String())
		default:
			why = fmt.Sprintf("its file records are already retired onto %s, which is not a live book; unfinished (%s) until that is settled", holder, tail.String())
		}
	}
	if n := tail.note(); n != "" {
		why += "; " + n
	}
	cur := retiredCurrent{"rows": "0", "retired_into": holder, "target_book_id": holder}
	cur.putN("retired_versions", len(heldIDs))
	cur.put("tail_pending", tail.String())
	row := repairs.Row{
		RowID: shell.ID, BookIDs: []string{shell.ID, holder}, Title: shell.Title,
		Class: class, Skipped: skipped, SkipReason: skipped, Reason: why,
		Risk: repairs.RiskLow, Current: cur,
		Members: []repairs.RowMember{{BookID: shell.ID, Title: shell.Title, Role: "shell"}, {BookID: holder, Role: "target"}},
	}
	if skipped != "" {
		row.SkipReason = why
	}
	// The fingerprint of an applicable tail row leaves the tail out: finishing
	// is idempotent and shrinks it, so a plan made before a cut-off run made
	// further progress stays applicable. A skipped row keeps it, so a book that
	// became finishable reads as changed.
	parts := []string{class, shell.ID, holder}
	if skipped != "" {
		parts = append(parts, tail.String())
	}
	h := sha256.New()
	for _, p := range append(parts, heldIDs...) {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	row.Fingerprint = hex.EncodeToString(h.Sum(nil))
	if r.detail {
		row.Detail = &retiredDetail{minAge: r.minAge, shell: shell, category: class,
			done: true, holder: holder, versionIDs: heldIDs, pending: tail, planned: planned}
	}
	return row, true, nil
}

// emptyRetiredVersion returns a retired version of shell, on holder, that holds
// no rows and that op opID itself made (nil when there is none): what a retire
// cut off between creating the version and the commit point leaves behind, found
// again by a resume of the SAME op. The oldest is returned so repeated retries
// converge on one.
//
// A version another op made is never returned, even when it is empty: the op
// that adopts it journals no book_version_create for it, so reverting the op that
// MADE it would delete a version holding the adopter's retired rows (review S3 of
// #4144), and an empty version is also what a later restore or unretire leaves,
// which is not a cut-off retire's. A later op mints its own version instead and
// the empty one stays, empty.
func (r *retiredRun) emptyRetiredVersion(shell, holder, opID string) (*database.BookVersion, error) {
	if r.retired == nil {
		return nil, nil
	}
	vs, err := r.retired.GetRetiredVersionsFromBook(shell)
	if err != nil {
		return nil, fmt.Errorf("read the retired versions of %s: %w", shell, err)
	}
	var held []database.BookFile
	heldRead := false
	sort.SliceStable(vs, func(i, j int) bool { return vs[i].CreatedAt.Before(vs[j].CreatedAt) })
	for i := range vs {
		if vs[i].BookID != holder || vs[i].Status != database.BookVersionStatusRetired || vs[i].RetireOpID != opID {
			continue
		}
		if !heldRead {
			if held, err = r.retired.GetRetiredBookFiles(holder); err != nil {
				return nil, fmt.Errorf("read the retired rows %s holds: %w", holder, err)
			}
			heldRead = true
		}
		n := 0
		for j := range held {
			if held[j].VersionID == vs[i].ID {
				n++
			}
		}
		if n == 0 {
			v := vs[i]
			return &v, nil
		}
	}
	return nil, nil
}

// pendingTail reads what steps 4 to 6 of a retire still have to do for shell.
// Of the shell's live external ids only the planned ones count as pending
// (plannedKey); the rest are counted as unplanned and left alone.
func (r *retiredRun) pendingTail(shellID string, planned map[string]bool) (retiredTail, error) {
	var t retiredTail
	exts, err := r.store.GetExternalIDsForBook(shellID)
	if err != nil {
		return t, fmt.Errorf("read the external ids of %s: %w", shellID, err)
	}
	for _, e := range exts {
		switch {
		case e.Tombstoned:
		case planned[plannedKey(e.Source, e.ExternalID)]:
			t.externalIDs++
		default:
			t.unplanned++
		}
	}
	b, err := r.book(shellID)
	if err != nil {
		return t, fmt.Errorf("read book %s: %w", shellID, err)
	}
	t.mergedInto = b != nil && retiredDeref(b.MergedIntoBookID) == ""
	chain, err := r.retired.GetRetiredBookFiles(shellID)
	if err != nil {
		return t, fmt.Errorf("read the retired rows %s holds: %w", shellID, err)
	}
	t.chainRows = len(chain)
	return t, nil
}

// retireWriter is the journaled write surface of one retire, and the seam the
// tests wrap to cut a retire off or observe its calls. Every method journals
// before it writes and writes nothing if the journal row cannot be recorded.
// The version, the rows and the re-home are repairs.Writer's own
// (RetireVersion, RehomeRetiredVersion), so their journal rows are the undo
// package's (undo.ChangeTypeBookVersionCreate, ChangeTypeBookFileRetire,
// ChangeTypeRetiredVersionRehome) in the form an op revert undoes; the
// external-id and merged-into steps are the fixer's, as the Writer's doc
// leaves them to the caller.
type retireWriter interface {
	// RecordPlan journals the decision a run worked from (repair_plan_record,
	// FieldName "row:<shellID>") on the holder, before the run's first write.
	RecordPlan(holderID, shellID string, rec []byte) error
	// RetireVersion journals and creates the retired version spec.VersionID on
	// the holder (a version an earlier, cut-off run of the same retire made is
	// found, not made again), then journals one book_file_retire row per file
	// and re-keys all of them from the shell to the holder in one atomic batch.
	// Nothing is deleted. A non-empty spec.CombineJournalID links the retire to
	// that combine (repairs.RetireSpec).
	RetireVersion(spec repairs.RetireSpec) error
	// ReassignExternalID moves one external-id mapping from the shell to the
	// holder (external_id_reassign).
	ReassignExternalID(shellID, holderID string, m database.ExternalIDMapping) error
	// SetMergedInto sets the shell's merged-into book to the holder when it is
	// empty (book_merged_into) and says whether it wrote.
	SetMergedInto(shellID, holderID string) (bool, error)
	// RehomeVersion moves a retired version, and its retired rows, the shell
	// holds onto the holder (retired_version_rehome).
	RehomeVersion(versionID, holderID string) error
}

type retiredBookGetter interface {
	GetBookByID(id string) (*database.Book, error)
}

type retiredExternalIDMover interface {
	ReassignExternalID(source, externalID, newBookID string) error
}

// journaledRetireWriter is retireWriter over repairs.Writer: its retire and
// re-home methods, and its journaling primitives (Journal, JournalSteps, Step)
// for the plan record, the external ids and the merged-into link.
type journaledRetireWriter struct {
	w     *repairs.Writer
	books retiredBookGetter
	ext   retiredExternalIDMover
}

func (f *retiredVersionsFixer) newJournaledRetireWriter(ctx context.Context, w *repairs.Writer) (retireWriter, error) {
	st := f.p.fixerStores(ctx)
	if st == nil {
		return nil, errors.New("database not initialized")
	}
	ops := st.OpsStore()
	if ops == nil {
		return nil, errors.New("database not initialized")
	}
	// Before the plan record: a store the Writer cannot retire through is
	// refused with nothing journaled.
	if err := repairs.CheckRetireSupport(w); err != nil {
		return nil, err
	}
	return &journaledRetireWriter{w: w, books: ops, ext: ops}, nil
}

func (a *journaledRetireWriter) RecordPlan(holderID, shellID string, rec []byte) error {
	return a.w.Journal(holderID, undo.ChangeTypeRepairPlanRecord, "row:"+shellID, "", string(rec))
}

func (a *journaledRetireWriter) RetireVersion(spec repairs.RetireSpec) error {
	return a.w.RetireVersion(spec)
}

func (a *journaledRetireWriter) ReassignExternalID(shellID, holderID string, m database.ExternalIDMapping) error {
	return a.w.Step(shellID, undo.ChangeTypeExternalIDReassign, "external_id:"+m.Source+"/"+m.ExternalID, shellID, holderID, func() error {
		return a.ext.ReassignExternalID(m.Source, m.ExternalID, holderID)
	})
}

func (a *journaledRetireWriter) SetMergedInto(shellID, holderID string) (bool, error) {
	b, err := a.books.GetBookByID(shellID)
	if err != nil {
		return false, fmt.Errorf("read book %s: %w", shellID, err)
	}
	if b == nil {
		return false, fmt.Errorf("%w: book %s is gone", repairs.ErrChangedSincePlan, shellID)
	}
	if retiredDeref(b.MergedIntoBookID) != "" {
		return false, nil // never overwrite a link something else wrote
	}
	target := holderID
	wrote := false
	// JournalSteps, not JournalStep: a Modify that finds the link set between
	// the read above and the write skips (ErrSkipBookWrite), which is not a
	// write, so its journal row is voided and the caller is told it did not
	// write.
	err = a.w.JournalSteps([]repairs.BookStep{{BookID: shellID, Entry: repairs.UndoEntry{
		ChangeType: undo.ChangeTypeBookMergedInto, Field: "merged_into_book_id", Old: "", New: holderID}}}, func() ([]bool, error) {
		set := false
		_, merr := a.w.Modify(shellID, func(cur *database.Book) error {
			set = false // fn may be retried; only the last attempt counts
			if retiredDeref(cur.MergedIntoBookID) != "" {
				return database.ErrSkipBookWrite
			}
			cur.MergedIntoBookID = &target
			set = true
			return nil
		})
		wrote = merr == nil && set
		return []bool{wrote}, merr
	})
	return wrote && err == nil, err
}

func (a *journaledRetireWriter) RehomeVersion(versionID, holderID string) error {
	return a.w.RehomeRetiredVersion(versionID, holderID)
}

// retiredVersionID is the id of the version one apply op mints for one shell.
// It is a function of (op id, shell id) so a resumed run, which replays the
// same op id, finds the version its cut-off run made instead of minting a
// second.
func retiredVersionID(opID, shellID string) string {
	sum := sha256.Sum256([]byte(opID + "\x00" + shellID))
	return "rv" + strings.ToUpper(hex.EncodeToString(sum[:12]))
}

// retirePlanRecord is the decision journaled before the first write.
type retirePlanRecord struct {
	Fixer     string   `json:"fixer"`
	RowID     string   `json:"row_id"`
	ShellID   string   `json:"shell_id"`
	TargetID  string   `json:"target_id"`
	Method    string   `json:"method"`
	Category  string   `json:"category"`
	VersionID string   `json:"version_id"`
	FileIDs   []string `json:"file_ids"`
	// ExternalIDs are the shell's live external ids, read under the merge lock
	// before the first write: the ones the retire moves to the holder, and the
	// only ones its tail ever moves (S2 of the review of #4144).
	ExternalIDs []plannedExternalID `json:"external_ids"`
	Fingerprint string              `json:"fingerprint"`
}

// plannedExternalID is one external id a retire planned to move.
type plannedExternalID struct {
	Source     string `json:"source"`
	ExternalID string `json:"external_id"`
}

func plannedKey(source, externalID string) string { return source + "\x00" + externalID }

// plannedExternalIDs returns the external ids (plannedKey) the plan records of
// the retired versions that hold rows for shell name, and how many of those
// versions have no record to read. A record is found through the version's
// RetireOpID and VersionID; a missing one (a purged journal, a version made
// outside this fixer) contributes nothing, so its ids are never moved.
func (r *retiredRun) plannedExternalIDs(shell string, held []database.BookVersion) (map[string]bool, int, error) {
	planned := map[string]bool{}
	missing := 0
	for i := range held {
		recs, err := r.opPlanRecords(held[i].RetireOpID)
		if err != nil {
			return nil, 0, err
		}
		found := false
		for _, rec := range recs[shell] {
			if rec.VersionID != held[i].ID {
				continue
			}
			found = true
			for _, e := range rec.ExternalIDs {
				planned[plannedKey(e.Source, e.ExternalID)] = true
			}
		}
		if !found {
			missing++
		}
	}
	return planned, missing, nil
}

// opPlanRecords reads the plan records this fixer journaled in op opID, by shell,
// once per apply session or plan (retiredShared.plans): a tail row would
// otherwise read the whole journal of its retire op, under the merge lock, once
// per shell. An op's plan records do not change once its run has ended, and a
// resume of it runs before the next plan, so the cache is not stale.
func (r *retiredRun) opPlanRecords(opID string) (map[string][]retirePlanRecord, error) {
	if opID == "" {
		return nil, nil
	}
	return cachedOnce(r.plans, opID, func() (map[string][]retirePlanRecord, error) {
		changes, err := r.store.GetOperationChanges(opID)
		if err != nil {
			return nil, fmt.Errorf("read the journal of operation %s: %w", opID, err)
		}
		out := map[string][]retirePlanRecord{}
		for _, c := range changes {
			if c == nil || c.Voided || c.ChangeType != undo.ChangeTypeRepairPlanRecord || !strings.HasPrefix(c.FieldName, "row:") {
				continue
			}
			var rec retirePlanRecord
			if json.Unmarshal([]byte(c.NewValue), &rec) != nil || rec.Fixer != retiredVersionsFixerID || rec.ShellID == "" {
				continue
			}
			out[rec.ShellID] = append(out[rec.ShellID], rec)
		}
		return out, nil
	})
}

// retiredProvenance is the version's MetadataJSON: what the shell was, so a
// reader of the retired version (and the "restore as a separate book" action)
// can say where it came from. The purge snapshot carries the rest.
type retiredProvenance struct {
	ShellTitle       string   `json:"shell_title"`
	ShellNarrator    string   `json:"shell_narrator,omitempty"`
	ShellAuthorID    *int     `json:"shell_author_id,omitempty"`
	VersionGroupID   string   `json:"version_group_id,omitempty"`
	Category         string   `json:"category"`
	Method           string   `json:"resolution_method,omitempty"`
	Rows             int      `json:"rows"`
	RowsMissing      int      `json:"rows_missing,omitempty"`
	RowsSamePath     int      `json:"rows_same_path,omitempty"`
	SharesPathsWith  []string `json:"shares_paths_with,omitempty"`
	RowsITunes       int      `json:"rows_itunes,omitempty"`
	TotalSizeBytes   int64    `json:"total_size_bytes,omitempty"`
	TotalDurationSec int      `json:"total_duration_seconds,omitempty"`
}

func (d *retiredDetail) provenance() retiredProvenance {
	p := retiredProvenance{ShellTitle: d.shell.Title, ShellNarrator: retiredDeref(d.shell.Narrator), ShellAuthorID: d.shell.AuthorID,
		VersionGroupID: d.groupID, Category: d.category, Method: d.targetMethod, Rows: len(d.files),
		RowsSamePath: d.sharedRows, SharesPathsWith: d.sharedWith, RowsITunes: d.itunesRows}
	for i := range d.files {
		if d.files[i].Missing {
			p.RowsMissing++
		}
		p.TotalSizeBytes += d.files[i].FileSize
		if sec, ok := d.files[i].DurationSec(); ok {
			p.TotalDurationSec += sec
		}
	}
	return p
}

// dominantFormat is the most common non-empty Format among the rows.
func dominantFormat(files []database.BookFileCore) string {
	count := map[string]int{}
	best := ""
	for i := range files {
		f := strings.ToLower(files[i].Format)
		if f == "" {
			continue
		}
		count[f]++
		if count[f] > count[best] || (count[f] == count[best] && f < best) {
			best = f
		}
	}
	return best
}

// retiredApplyErr maps a store refusal to the engine's outcome. An index key
// that cannot be proven free of another live owner is a transient condition
// (memdb warming up): retry_later, the same plan can be applied again. A holder
// or row that is no longer what the plan named is changed_since_plan.
func retiredApplyErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, repairs.ErrChangedSincePlan), errors.Is(err, repairs.ErrRetryLater):
		return err
	case errors.Is(err, database.ErrRetireIndexIncomplete):
		return fmt.Errorf("%w: %w", repairs.ErrRetryLater, err)
	case errors.Is(err, repairs.ErrNoWritesWriter):
		// The engine ran this apply without the scan stand-down (it read the
		// flag off), and the flag is on now: nothing was written, run it again.
		return fmt.Errorf("%w: the apply flag changed as the run started: %w", repairs.ErrRetryLater, err)
	case errors.Is(err, database.ErrBookFileOwnerMissing), errors.Is(err, database.ErrBookFileRetired),
		errors.Is(err, database.ErrRetiredVersionMismatch):
		return fmt.Errorf("%w: %w", repairs.ErrChangedSincePlan, err)
	}
	return err
}

// Writes implements repairs.Fixer: RetireVersion, RehomeRetiredVersion and the journal steps (book_files,
// operations), and the external-id mappings it moves through its store
// (ReassignExternalID: external_ids). The applied-decision records it keeps
// (decision:) are no declared resource of any kind.
func (f *retiredVersionsFixer) Writes() []bookres.Resource {
	return []bookres.Resource{bookres.BookFiles, bookres.Operations, bookres.ExternalIDs}
}

// Apply retires one row (see the file comment). fresh is a row from Replan: its
// Detail carries what Replan read. While the flag is off this refuses, as the
// routes and the engine already did.
func (f *retiredVersionsFixer) Apply(ctx context.Context, w *repairs.Writer, fresh repairs.Row) error {
	if !f.applyOnFor(ctx) {
		return retiredFlagFlipped(fresh.RowID)
	}
	d, ok := fresh.Detail.(*retiredDetail)
	if !ok || d == nil {
		return fmt.Errorf("%s: row %s carries no decision (it did not come from a re-plan)", retiredVersionsFixerID, fresh.RowID)
	}
	if w == nil {
		return fmt.Errorf("%s: no writer", retiredVersionsFixerID)
	}
	rw, err := f.retireWriterFor(ctx, w)
	if err != nil {
		// The Writer's own refusal of a run that had no stand-down (the flag
		// flipped as the run started) is the first thing the constructor can
		// return now that it asks the Writer; classify it like any other.
		return retiredApplyErr(err)
	}
	// Held for the whole row: a merge must not interleave with rows moving
	// between books. Counted (LockMergeRMW), because this writes book_file
	// rows (merge/serialize.go). The wait renews the stand-down lease and
	// refuses the row, nothing written, if it lapses.
	if err := w.LockWaiting(ctx, "the merge lock", merge.LockMergeRMW, merge.UnlockMergeRMW); err != nil {
		return err
	}
	defer merge.UnlockMergeRMW()

	run, err := f.newRunWithMinAge(ctx, d.minAge)
	if err != nil {
		return err
	}
	run.detail = true
	if run.retired == nil {
		return fmt.Errorf("%s: the store cannot read retired rows, so a retire cannot be checked", retiredVersionsFixerID)
	}
	if run.versions == nil {
		return fmt.Errorf("%s: the store cannot read book versions, so an unfinished swap cannot be ruled out", retiredVersionsFixerID)
	}
	b, err := run.store.GetBookByID(fresh.RowID)
	if err != nil {
		return fmt.Errorf("read book %s: %w", fresh.RowID, err)
	}
	if b == nil || !b.IsSoftDeleted() {
		return fmt.Errorf("%w: under the merge lock: the book is no longer in the trash", repairs.ErrChangedSincePlan)
	}
	locked, err := run.classify(ctx, b.Core())
	if err != nil {
		return fmt.Errorf("re-check under the merge lock: %w", err)
	}
	ld, _ := locked.Detail.(*retiredDetail)
	if ld == nil {
		return fmt.Errorf("%s: row %s: the re-check returned no decision", retiredVersionsFixerID, fresh.RowID)
	}
	if d.done {
		// Finishing a book whose rows are already retired: only the tail, and
		// only onto the holder the row was re-planned with. A fresh plan's tail
		// row and the re-plan of a cut-off run's planned row both come here.
		if locked.Class != retCatTailPending || !ld.done || ld.holder != d.holder {
			return fmt.Errorf("%w: under the merge lock: %s", repairs.ErrChangedSincePlan, locked.Reason)
		}
		// A run cut off between RetireVersion and recordApplied (or whose record
		// write failed) left these versions with no `applied` record, and the
		// tail is the only thing that will ever visit them again. recordApplied
		// is idempotent (RecordUnlessSeen), so a version that already has its
		// record gets none. This recovers a failed record write only while a
		// tail is still pending: a retire with nothing left to finish
		// (already_retired) never comes here, and its missing record stays
		// missing (todo.d/2026-10-28-retired-versions-decision-record-gaps.md).
		f.recordAppliedForVersions(ctx, w, run, ld.shell.ID, ld.holder, ld.versionIDs)
		return f.finishRetire(ctx, rw, run, ld.shell.ID, ld.holder, 0, ld.planned)
	}
	if locked.RetryLater {
		// A transient hold that appeared since the re-plan (a swap of the shell
		// stuck in between): nothing written, the same plan applies once it clears.
		return fmt.Errorf("%w: under the merge lock: %s", repairs.ErrRetryLater, locked.SkipReason)
	}
	if locked.Fingerprint != fresh.Fingerprint || !locked.Applicable() {
		why := locked.Reason
		if !locked.Applicable() {
			why = locked.SkipReason
		}
		return fmt.Errorf("%w: under the merge lock: %s", repairs.ErrChangedSincePlan, why)
	}
	if len(ld.combineJournals) > 1 {
		// Named by several unreversed combines: RetireSpec links one, and the
		// others' undo would not find the retire. Held, as Replan holds it.
		return fmt.Errorf("%w: under the merge lock: %s", repairs.ErrRetryLater, combineMultiJournalWhy(ld.combineJournals))
	}
	return f.retire(ctx, w, rw, run, ld, locked)
}

// retire writes steps 1 to 6 for one re-checked row.
func (f *retiredVersionsFixer) retire(ctx context.Context, w *repairs.Writer, rw retireWriter, run *retiredRun, d *retiredDetail, locked repairs.Row) error {
	shell, holder := d.shell.ID, d.targetID
	if holder == "" || len(d.files) == 0 {
		return fmt.Errorf("%s: row %s has no target or no rows to retire", retiredVersionsFixerID, shell)
	}
	// Before the first write: a canceled run has written nothing, which is not
	// the partial state a cancel after a write is.
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: canceled before the first write: %w", repairs.ErrRetryLater, err)
	}
	// A version an earlier, cut-off run of THIS op left with no rows is adopted,
	// not joined by a second empty one; one another op left is not (S3).
	adopted, err := run.emptyRetiredVersion(shell, holder, w.OpID())
	if err != nil {
		return err
	}
	versionID := retiredVersionID(w.OpID(), shell)
	if adopted != nil {
		versionID = adopted.ID
	}
	fileIDs := make([]string, len(d.files))
	for i := range d.files {
		fileIDs[i] = d.files[i].ID
	}
	sort.Strings(fileIDs)
	// The external ids this retire will move, read now, under the merge lock and
	// before the first write: the plan record names them and the tail moves
	// only them.
	exts, err := run.store.GetExternalIDsForBook(shell)
	if err != nil {
		return fmt.Errorf("read the external ids of %s: %w", shell, err)
	}
	planned := map[string]bool{}
	plannedIDs := []plannedExternalID{}
	for _, e := range exts {
		if !e.Tombstoned && !planned[plannedKey(e.Source, e.ExternalID)] {
			planned[plannedKey(e.Source, e.ExternalID)] = true
			plannedIDs = append(plannedIDs, plannedExternalID{Source: e.Source, ExternalID: e.ExternalID})
		}
	}
	sort.Slice(plannedIDs, func(i, j int) bool {
		if plannedIDs[i].Source != plannedIDs[j].Source {
			return plannedIDs[i].Source < plannedIDs[j].Source
		}
		return plannedIDs[i].ExternalID < plannedIDs[j].ExternalID
	})
	rec, err := json.Marshal(retirePlanRecord{Fixer: retiredVersionsFixerID, RowID: shell, ShellID: shell, TargetID: holder,
		Method: d.targetMethod, Category: d.category, VersionID: versionID, FileIDs: fileIDs, ExternalIDs: plannedIDs,
		Fingerprint: locked.Fingerprint})
	if err != nil {
		return fmt.Errorf("encode the plan record of %s: %w", shell, err)
	}
	if err := rw.RecordPlan(holder, shell, rec); err != nil {
		return retiredApplyErr(err)
	}
	prov, err := json.Marshal(d.provenance())
	if err != nil {
		return fmt.Errorf("encode the provenance of %s: %w", shell, err)
	}
	spec := repairs.RetireSpec{
		Shell: shell, Holder: holder, VersionID: versionID, FileIDs: fileIDs,
		Format: dominantFormat(d.files), Source: retiredVersionSource,
		SourceOriginalPath: d.shell.FilePath, MetadataJSON: string(prov),
		// The clock of the run, stamped once: a resumed run reuses the version
		// the cut-off run journaled.
		Now: run.now,
	}
	if d.shell.CreatedAt != nil {
		spec.IngestDate = d.shell.CreatedAt.UTC()
	}
	if len(d.combineJournals) == 1 {
		spec.CombineJournalID = d.combineJournals[0]
	}
	// A version the cut-off run left (adopted above) is found by its id and
	// verified by the Writer, not created again. The version and the rows are
	// one call, so the rows are the commit point: a refusal before the batch
	// wrote no row, so it is not partial.
	steps := 0
	if err := rw.RetireVersion(spec); err != nil {
		if errors.Is(err, database.ErrBookFileDurabilityUnknown) {
			// Applied, durability unknown: the rows are retired.
			return fmt.Errorf("%w: the retire batch was applied but its fsync failed: %w", repairs.ErrPartiallyApplied, err)
		}
		return retiredApplyErr(err)
	}
	steps++
	// The retire has committed: write its decision record. It is a label, so
	// the tail below runs whether or not it lands.
	f.recordApplied(ctx, w.Provenance(), w.OpID(), shell, holder, versionID)
	return f.finishRetire(ctx, rw, run, shell, holder, steps, planned)
}

// retiredApplyLog logs the decision-record failures of an apply, which the
// engine's per-row result has no place for.
var retiredApplyLog = logger.New("maintenance")

// recordApplied writes the `applied` decision record of one retired-versions
// row whose retire has committed (decisions.RecordRetiredApplied): the entity is
// the shell, the target the holder, and (version, op) is what makes a retry of
// the same row the same record (RecordUnlessSeen), so a run resumed after a
// cut-off writes it once.
//
// `applied` is a label that vetoes nothing, so a failure to write it never
// fails the row or stops its tail: the rows are retired and journaled, which is
// what a revert reads. The failure is logged with the ids so the record can be
// found missing.
//
// prov is the plan op and actor of the run that made the retire (the Writer's
// Provenance for this run's own retire, retireOpProvenance for the retire of an
// earlier op): the record says which plan it came from and who ran it. A retire
// with no actor, one a system enqueued, is recorded as automatic.
func (f *retiredVersionsFixer) recordApplied(ctx context.Context, prov repairs.ApplyProvenance, opID, shell, holder, versionID string) {
	// The record is written through the run's own store (the fixer stores on
	// ctx), like every other write of the row; a nil store is the same refusal
	// recordRetiredVersionApplied has always answered.
	var ops OpsStore
	if st := f.p.fixerStores(ctx); st != nil {
		ops = st.OpsStore()
	}
	_, err := recordRetiredVersionApplied(ops, decisions.RetiredVersionsEvent{
		ShellID: shell, TargetID: holder, VersionID: versionID, OpID: opID, PlanRowID: shell,
		PlanOpID: prov.PlanOpID, ActorUserID: prov.ActorUserID, ActorName: prov.ActorName,
		ReasonText: "the shell's files were retired under its holder",
	})
	if err != nil {
		retiredApplyLog.Error("retired-versions: applied decision record not written for shell=%s holder=%s version=%s op=%s: %v",
			logger.SanitizeLogValue(shell), logger.SanitizeLogValue(holder), logger.SanitizeLogValue(versionID),
			logger.SanitizeLogValue(opID), err)
	}
}

// recordAppliedForVersions writes the `applied` record of each of the shell's
// retired versions in versionIDs that holds rows, from the version's own id and
// the op that retired it (recordApplied), with that op's own plan and actor:
// w's when this run is the retiring op, else read from the retiring op's record
// (retireOpProvenance), as the running op is not who ran that retire. The
// finish-the-tail path calls it: a
// retire that was cut off after its commit point never reached recordApplied in
// the run that made it. A version with no retire op id predates the records and
// cannot be told from any other, so it gets none. As the record is a label, a
// failure to read the versions is logged and never stops the tail.
//
// The record names the holder as it is now, which can differ from the holder of
// the original op if the version was rehomed since. Dedup is by (version, op)
// and unaffected; only the recorded provenance of the target differs.
func (f *retiredVersionsFixer) recordAppliedForVersions(ctx context.Context, w *repairs.Writer, run *retiredRun, shell, holder string, versionIDs []string) {
	if len(versionIDs) == 0 {
		return
	}
	vs, err := run.retired.GetRetiredVersionsFromBook(shell)
	if err != nil {
		retiredApplyLog.Error("retired-versions: applied decision records not written for shell=%s holder=%s: read its retired versions: %v",
			logger.SanitizeLogValue(shell), logger.SanitizeLogValue(holder), err)
		return
	}
	for i := range vs {
		if v := &vs[i]; v.RetireOpID != "" && slices.Contains(versionIDs, v.ID) {
			prov := w.Provenance()
			if v.RetireOpID != w.OpID() {
				prov = f.retireOpProvenance(ctx, w, v.RetireOpID)
			}
			f.recordApplied(ctx, prov, v.RetireOpID, shell, holder, v.ID)
		}
	}
}

// retireOpProvenance is the plan and actor of the apply run opID, read from core;
// for an apply from before jobs ran on core, from its operation row (the plan op
// id from its params, the actor from the row). It is
// the zero provenance (an automatic record) when neither can be read, as a
// discarded run's cannot, or names none. A label's provenance never fails the
// tail, so a read failure is logged and the record is written without it.
func (f *retiredVersionsFixer) retireOpProvenance(ctx context.Context, w *repairs.Writer, opID string) repairs.ApplyProvenance {
	switch prov, err := w.ProvenanceOf(ctx, opID); {
	case err == nil:
		return prov
	case !errors.Is(err, tasks.ErrRunNotFound):
		retiredApplyLog.Error("retired-versions: provenance of retire run %s not read, its applied record will be automatic: %v",
			logger.SanitizeLogValue(opID), err)
		return repairs.ApplyProvenance{}
	}
	st := f.p.fixerStores(ctx)
	if st == nil {
		return repairs.ApplyProvenance{}
	}
	reader, ok := st.OperationQueueStore().(repairs.OpReader)
	if !ok {
		return repairs.ApplyProvenance{}
	}
	row, err := reader.GetOperationV2(opID)
	if err != nil {
		retiredApplyLog.Error("retired-versions: provenance of retire op %s not read, its applied record will be automatic: %v",
			logger.SanitizeLogValue(opID), err)
		return repairs.ApplyProvenance{}
	}
	if row == nil {
		return repairs.ApplyProvenance{}
	}
	var prov repairs.ApplyProvenance
	var params repairs.ApplyParams
	if json.Unmarshal([]byte(row.Params), &params) == nil {
		prov.PlanOpID = params.PlanOpID
	}
	if row.ActorUserID != nil {
		prov.ActorUserID = *row.ActorUserID
	}
	return prov
}

// finishRetire is steps 4 to 6: the shell's external ids, its merged-into link
// and the chain. Every one is idempotent (an id already moved is no longer on
// the shell; merged-into is set only while empty; re-homed rows are no longer
// held by the shell), so it is also what a resume runs. planned is the set of
// external ids (plannedKey) the retire's plan record names: only those move.
// steps counts the writes
// already made by this call's row, so a failure after the commit point is a
// partial apply.
func (f *retiredVersionsFixer) finishRetire(ctx context.Context, rw retireWriter, run *retiredRun, shell, holder string, steps int, planned map[string]bool) error {
	partial := func(err error) error {
		err = retiredApplyErr(err)
		if steps == 0 {
			return err
		}
		return fmt.Errorf("%w: after %d step(s): %w", repairs.ErrPartiallyApplied, steps, err)
	}
	// A resume that has not written yet is a partial apply too: its rows are
	// retired, so a failure leaves the row unfinished, not untouched.
	if steps == 0 {
		steps = 1
	}
	exts, err := run.store.GetExternalIDsForBook(shell)
	if err != nil {
		return partial(fmt.Errorf("read the external ids of %s: %w", shell, err))
	}
	for _, e := range exts {
		if e.Tombstoned {
			// A tombstoned mapping records an id taken off this book: it stays
			// on the shell rather than land on the holder (as every retire does).
			continue
		}
		if !planned[plannedKey(e.Source, e.ExternalID)] {
			// Attached after the retire's plan record (or no record names it):
			// no guard ever judged it, so it stays on the shell.
			continue
		}
		if err := ctx.Err(); err != nil {
			return partial(err)
		}
		if err := rw.ReassignExternalID(shell, holder, e); err != nil {
			return partial(fmt.Errorf("move external id %s/%s to %s: %w", e.Source, e.ExternalID, holder, err))
		}
		steps++
	}
	if err := ctx.Err(); err != nil {
		return partial(err)
	}
	wrote, err := rw.SetMergedInto(shell, holder)
	if err != nil {
		return partial(fmt.Errorf("set merged-into of %s: %w", shell, err))
	}
	if wrote {
		steps++
	}
	chain, err := run.retired.GetRetiredBookFiles(shell)
	if err != nil {
		return partial(fmt.Errorf("read the retired rows %s holds: %w", shell, err))
	}
	seen := map[string]bool{}
	var versions []string
	for i := range chain {
		if v := chain[i].VersionID; v != "" && !seen[v] {
			seen[v] = true
			versions = append(versions, v)
		}
	}
	sort.Strings(versions)
	for _, vid := range versions {
		if err := ctx.Err(); err != nil {
			return partial(err)
		}
		if err := rw.RehomeVersion(vid, holder); err != nil {
			return partial(fmt.Errorf("re-home retired version %s onto %s: %w", vid, holder, err))
		}
		steps++
	}
	return nil
}
