// file: internal/plugins/maintenance/stale_merge_marks_fixer.go
// guid: 47f9ccd4-2b39-49ed-b034-94f574a48f8f

package maintenance

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/audioguard"
	"github.com/falkcorp/audiobook-organizer/internal/audioutil"
	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
)

// staleMergeMarksFixerID is the Repairs-lane id of the stale merge mark fixer.
const staleMergeMarksFixerID = "maintenance.stale-merge-marks"

// staleMergeMarkField is the one book field the fixer writes, by its JSON name.
const staleMergeMarkField = "merged_into_book_id"

// Classes of a row: what the mark points at.
const (
	// smClassTargetGone: the chain of marks ends at a book in the trash or at
	// one that no longer exists, so nothing live took this book's place.
	smClassTargetGone = "target_gone"
	// smClassOwnGroup: it ends at a live book of this book's own version
	// group that Audiobookshelf does not list.
	smClassOwnGroup = "own_version"
	// smClassElsewhere: it ends at a live, unlisted book outside the group.
	smClassElsewhere = "target_elsewhere"
	// smClassBothListed: another copy of the book is listed too.
	smClassBothListed = "both_listed"
	// smClassLoop: the marks loop, or never end.
	smClassLoop  = "mark_loop"
	smClassError = "error"
)

// Holds: why a row is listed but never written.
const (
	smSkipBothListed = "both_listed"
	smSkipElsewhere  = "target_in_other_group"
	smSkipLoop       = "mark_loop"
	smSkipNoAudio    = "no_playable_audio"
	smSkipNotOnDisk  = "files_not_as_recorded"
	smSkipShell      = "retired_shell"
	smSkipShorter    = "shorter_than_target"
	smSkipNotListed  = "not_listed"
	smSkipNotMarked  = "no_longer_marked"
	smSkipGone       = "gone"
	smSkipError      = "error"
)

// smFlagSyncRedirect: the book's Audiobookshelf id still forwards to another
// book. The mark is what stops maintenance.backfill-sync-ids from removing that
// redirect, so that job has to run after an apply.
const smFlagSyncRedirect = "sync_redirect_present"

// smFlagSizeDrift: a file is not exactly its recorded size, by no more than
// smSizeSlack.
const smFlagSizeDrift = "size_differs_from_record"

// smSizeSlack is how far a file may be from its recorded size. A tag write that
// did not update the record moves it by a few kilobytes; other audio moves it
// by far more. Nothing is removed on the strength of this check.
const smSizeSlack = 256 << 10

// smMinRuntimePermille is how much of the target's runtime a book must have
// before its mark is called stale without a person: a shorter book may be a
// fragment that really was merged into the full copy.
const smMinRuntimePermille = 950

// staleMergeMarksFixer clears the merged-into mark of books that are not
// merged away: Audiobookshelf lists them and their audio is on disk.
//
// WHY THESE BOOKS EXIST. A book carrying a mark counts as retired
// (database.Book.IsRetired), so the genre, description, ASIN and candidate jobs
// skip it, dedup never pairs it and the sync-id backfill leaves its stale
// redirect alone. But neither the Audiobookshelf filter nor the library reads
// the mark, so a copy that became its group's main version after the merge, or
// whose merge target was later trashed, is a book people play that no job
// maintains.
//
// WHAT IT CLEARS. A listed book whose files are all on disk at their recorded
// size (within smSizeSlack), when the marks lead to a book that is gone, or to an
// unlisted book of its own version group, and that book is not longer than it. Audio either book holds twice
// counts once.
//
// WHAT IT HOLDS. A book with another listed copy (a real duplicate pair: which
// one to keep is the owner's choice), also when only the recording says so and
// not a mark or a version group, one whose target is a live book of
// another group, one shorter than its target, one with no playable audio, and
// a loop. Held rows are listed with the reason and never written.
//
// NOT THE SAME AS ITS NEIGHBOURS. version-group-primary-repair clears a mark
// only to crown a copy of a group with no main version; the books here already
// are the main version. maintenance.merge-cleanup is a preview over every
// marked book that asks whether the two are the same WORK; this one asks only
// whether the mark is still true of a book that is listed.
//
// Clearing the mark changes nothing else: no file, no file record, no primary
// flag, no trash bit. The set of books Audiobookshelf lists stays the same.
//
// CONCURRENCY. The plan is a bounded pool over the listed marked books. Each
// worker writes only its own row slot; nothing is written to a book.
type staleMergeMarksFixer struct {
	p *Plugin

	// listed is the listing Replan reuses for up to hcIndexTTL.
	mu      sync.Mutex
	listed  []hcListedBook
	indexed time.Time
}

func newStaleMergeMarksFixer(p *Plugin) *staleMergeMarksFixer { return &staleMergeMarksFixer{p: p} }

var _ repairs.Fixer = (*staleMergeMarksFixer)(nil)

func (f *staleMergeMarksFixer) ID() string { return staleMergeMarksFixerID }
func (f *staleMergeMarksFixer) Title() string {
	return "Clear old merged marks on listed books"
}
func (f *staleMergeMarksFixer) Description() string {
	return "Some books that Audiobookshelf lists still carry a mark saying they were merged into another book, so " +
		"the genre, description and matching jobs skip them. Apply removes the mark when the other book is gone, or " +
		"is an older, unlisted copy in the same version group, and this book's audio is on disk. It changes nothing " +
		"else: no book is merged, trashed or hidden and no file is touched. Books with a second listed copy, books " +
		"whose target is in another version group, books shorter than the other book and books with no playable audio " +
		"are listed held and are not written."
}

// Meta implements repairs.Fixer.
func (f *staleMergeMarksFixer) Meta() repairs.Meta {
	return repairs.Meta{
		Group:   repairs.GroupVersions,
		Rank:    5,
		Summary: "Removes a leftover merged mark from books that are still listed, so jobs stop skipping them.",
	}
}

// staleMergeReader is every read the fixer makes.
type staleMergeReader interface {
	GetBookByID(id string) (*database.Book, error)
	GetBookFiles(bookID string) ([]database.BookFile, error)
	GetBooksByVersionGroup(groupID string) ([]database.Book, error)
}

var _ staleMergeReader = OpsStore(nil)

func (f *staleMergeMarksFixer) store(ctx context.Context) (OpsStore, error) {
	st := f.p.fixerStores(ctx)
	if st == nil || st.OpsStore() == nil {
		return nil, fmt.Errorf("%s: database not initialized", staleMergeMarksFixerID)
	}
	return st.OpsStore(), nil
}

// Plan lists every listed book that carries a mark. It is the dry run.
func (f *staleMergeMarksFixer) Plan(ctx context.Context, _ json.RawMessage, rep repairs.Reporter) ([]repairs.Row, error) {
	store, err := f.store(ctx)
	if err != nil {
		return nil, err
	}
	cores, err := store.GetAllBooksCoreComplete(0, 0)
	if err != nil {
		return nil, fmt.Errorf("list books: %w", err)
	}
	others, err := f.listing(ctx, store, cores)
	if err != nil {
		return nil, err
	}
	listed := database.ABSLibraryFilter()
	var ids, titles []string
	for i := range cores {
		if mcDeref(cores[i].MergedIntoBookID) != "" && listed.MatchesCore(&cores[i]) {
			ids, titles = append(ids, cores[i].ID), append(titles, cores[i].Title)
		}
	}
	rows := make([]repairs.Row, len(ids))
	var done atomic.Int64
	runErr := taskkit.RunItems(ctx, rep, indexesOf(len(ids)), func(ctx context.Context, i int) error {
		defer done.Add(1)
		row, err := classifyStaleMark(ctx, store, others, ids[i])
		if err != nil {
			row = smHeld(repairs.Row{RowID: ids[i], BookIDs: []string{ids[i]}, Title: titles[i], Class: smClassError},
				smSkipError, err.Error())
		}
		rows[i] = row
		return nil
	}, taskkit.ItemsOptions{
		Concurrency: min(runtime.NumCPU(), 8),
		ErrMode:     taskkit.ErrModeCollect,
		// Label runs inside the workers: it reads only the atomic.
		Label: func(_, total int) string { return fmt.Sprintf("Merged marks %d/%d", done.Load(), total) },
	})
	if runErr != nil {
		return nil, runErr
	}
	_ = rep.Log(slog.LevelInfo, smSummary(rows))
	return rows, nil
}

// Replan classifies one book again from fresh reads, by the code Plan runs.
func (f *staleMergeMarksFixer) Replan(ctx context.Context, _ json.RawMessage, planned repairs.Row, _ repairs.Reporter) (repairs.Row, error) {
	store, err := f.store(ctx)
	if err != nil {
		return repairs.Row{}, err
	}
	others, err := f.listing(ctx, store, nil)
	if err != nil {
		return repairs.Row{}, err
	}
	return classifyStaleMark(ctx, store, others, planned.RowID)
}

// listing is every listed book with audio. Plan passes the books it just read;
// Replan passes nil and gets the last listing while it is fresh.
func (f *staleMergeMarksFixer) listing(ctx context.Context, store OpsStore, cores []database.BookCore) ([]hcListedBook, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if cores == nil {
		if !f.indexed.IsZero() && time.Since(f.indexed) < hcIndexTTL {
			return f.listed, nil
		}
		var err error
		if cores, err = store.GetAllBooksCoreComplete(0, 0); err != nil {
			return nil, fmt.Errorf("list books: %w", err)
		}
	}
	listed, err := hcListed(ctx, store, cores)
	if err != nil {
		return nil, err
	}
	f.listed, f.indexed = listed, time.Now()
	return listed, nil
}

// Writes implements repairs.Fixer: Journal (operations) beside Modify.
func (f *staleMergeMarksFixer) Writes() []bookres.Resource {
	return []bookres.Resource{bookres.Operations}
}

// Apply clears the mark, a compare-and-set inside the write lock: a book whose
// mark changed (it was merged again), or that is no longer listed, is refused
// as changed_since_plan. nil, not "", because the metadata-hash index reads any
// non-nil value as merged.
func (f *staleMergeMarksFixer) Apply(_ context.Context, w *repairs.Writer, fresh repairs.Row) error {
	target := fresh.Current[staleMergeMarkField]
	if fresh.Skipped != "" || target == "" {
		return fmt.Errorf("%s: row %s is held and is never written", staleMergeMarksFixerID, fresh.RowID)
	}
	changed, err := w.Modify(fresh.RowID, func(b *database.Book) error {
		if mcDeref(b.MergedIntoBookID) != target {
			return fmt.Errorf("%w: the merged mark of book %s changed", repairs.ErrChangedSincePlan, b.ID)
		}
		if !database.ABSLibraryFilter().Matches(b) {
			return fmt.Errorf("%w: book %s is no longer listed", repairs.ErrChangedSincePlan, b.ID)
		}
		b.MergedIntoBookID = nil
		return nil
	})
	if err != nil {
		return err
	}
	if !slices.Contains(changed, staleMergeMarkField) {
		return fmt.Errorf("book %s: the write committed but recorded no %s change", fresh.RowID, staleMergeMarkField)
	}
	if jerr := w.Journal(fresh.RowID, undo.ChangeTypeBookMergedInto, staleMergeMarkField, target, ""); jerr != nil {
		return fmt.Errorf("%w: the mark of book %s was cleared but not journaled: %w", repairs.ErrPartiallyApplied, fresh.RowID, jerr)
	}
	return nil
}

// smHeld turns r into a held row.
func smHeld(r repairs.Row, kind, why string) repairs.Row {
	r.Skipped, r.SkipReason, r.Reason, r.Proposed, r.Risk = kind, why, why, nil, repairs.RiskReview
	r.Fingerprint = smFingerprint(&r)
	return r
}

// classifyStaleMark reads one marked book, the books its marks lead to and
// their version groups, and decides the row. others are the books Audiobookshelf
// lists.
func classifyStaleMark(ctx context.Context, store staleMergeReader, others []hcListedBook, id string) (repairs.Row, error) {
	r := repairs.Row{RowID: id, BookIDs: []string{id}, Risk: repairs.RiskLow}
	b, err := store.GetBookByID(id)
	if err != nil {
		return r, fmt.Errorf("read book %s: %w", id, err)
	}
	listed := database.ABSLibraryFilter()
	switch {
	case b == nil:
		return smHeld(r, smSkipGone, "the book no longer exists"), nil
	case mcDeref(b.MergedIntoBookID) == "":
		r.Title = b.Title
		return smHeld(r, smSkipNotMarked, "the book carries no merged mark"), nil
	case !listed.Matches(b):
		r.Title = b.Title
		return smHeld(r, smSkipNotListed, "Audiobookshelf does not list the book"), nil
	}
	r.Title = b.Title
	r.Current = map[string]string{staleMergeMarkField: *b.MergedIntoBookID}

	chain, err := mcWalkChain(b, store.GetBookByID)
	if err != nil {
		return r, err
	}
	hops := make([]string, 0, len(chain.Hops))
	for _, h := range chain.Hops {
		hops = append(hops, h.ID+":"+h.State)
		if h.ID != id {
			r.BookIDs = append(r.BookIDs, h.ID)
		}
	}
	r.Current["chain"] = strings.Join(hops, ",")
	r.BookIDs = mcUnique(r.BookIDs)

	files, err := store.GetBookFiles(id)
	if err != nil {
		return r, fmt.Errorf("read files of %s: %w", id, err)
	}
	present := smPresent(files)
	own := mcOnDiskRuntime(b, files)
	r.Current["files_present"] = strconv.Itoa(len(present))
	r.Current["files_missing"] = strconv.Itoa(len(files) - len(present))
	r.Current["runtime_seconds"] = strconv.Itoa(own.Seconds)

	if err := smNoteSyncRedirect(store, &r); err != nil {
		return r, err
	}
	pairs, err := smOtherListed(store, b, chain)
	if err != nil {
		return r, err
	}

	group := mcDeref(b.VersionGroupID)
	target := smChainEnd(chain)
	switch {
	case len(pairs) > 0:
		r.Class = smClassBothListed
	case chain.End == mcEndDead:
		r.Class = smClassTargetGone
	case chain.End != mcEndLive:
		r.Class = smClassLoop
	case group != "" && target != nil && mcDeref(target.VersionGroupID) == group:
		r.Class = smClassOwnGroup
	default:
		r.Class = smClassElsewhere
	}

	// What the target holds is shown for every row it can be read for: a
	// person choosing between two listed copies needs it most.
	var theirs database.BookRuntime
	var targetFiles []database.BookFile
	if target != nil {
		tf, err := store.GetBookFiles(target.ID)
		if err != nil {
			return r, fmt.Errorf("read files of %s: %w", target.ID, err)
		}
		targetFiles = smPresent(tf)
		theirs = mcOnDiskRuntime(target, tf)
		r.Current["target_title"] = target.Title
		r.Current["target_state"] = mcDeref(target.LibraryState)
		r.Current["target_files_present"] = strconv.Itoa(len(targetFiles))
		r.Current["target_runtime_seconds"] = strconv.Itoa(theirs.Seconds)
	}

	if len(pairs) > 0 {
		r.Current["other_listed"] = strings.Join(pairs, ",")
		r.BookIDs = mcUnique(append(r.BookIDs, pairs...))
		return smHeld(r, smSkipBothListed, "another copy of this book is listed too ("+strings.Join(pairs, ", ")+"); which one to keep is a person's choice"), nil
	}
	if r.Class == smClassLoop {
		return smHeld(r, smSkipLoop, "the merged marks loop or never end"), nil
	}
	held, err := database.RetiredRowsHeldFor(store, id)
	if err != nil {
		return r, fmt.Errorf("read the retired file records of %s: %w", id, err)
	}
	if held > 0 {
		return smHeld(r, smSkipShell, fmt.Sprintf("%d of this book's file records were moved onto another book, so its merge did happen", held)), nil
	}
	if len(present) == 0 {
		return smHeld(r, smSkipNoAudio, "the book has no file that is not marked missing"), nil
	}
	if why := audioguard.NotOnDiskWithin(b, present, smSizeSlack); why != "" {
		return smHeld(r, smSkipNotOnDisk, why), nil
	}
	onDisk := fmt.Sprintf("%d file(s) on disk at their recorded size", len(present))
	if why := audioguard.NotOnDisk(b, present); why != "" {
		r.Risk = repairs.RiskReview
		r.Flags = append(r.Flags, smFlagSizeDrift)
		r.Current["size_drift"] = why
		onDisk = fmt.Sprintf("%d file(s) on disk, within %d KB of their recorded size", len(present), smSizeSlack>>10)
	}
	if r.Class == smClassElsewhere {
		return smHeld(r, smSkipElsewhere, "the mark leads to "+target.ID+", a live book in another version group that is not listed"), nil
	}
	if why := hcListedElsewhere(&hcCopy{book: b, present: present}, others); why != "" {
		r.Class = smClassBothListed
		return smHeld(r, smSkipBothListed, why+"; which one to keep is a person's choice"), nil
	}
	if target != nil {
		kept, repeats, err := smDistinctFiles(ctx, present)
		if err != nil {
			return smHeld(r, smSkipNotOnDisk, "a file could not be read: "+err.Error()), nil
		}
		if repeats > 0 {
			own = database.ComputeBookRuntime(nil, kept)
			r.Evidence = append(r.Evidence, fmt.Sprintf("%d file(s) of this book repeat the audio of another of its files", repeats))
		}
		// When a target file cannot be read all of them stay counted, which
		// can only hold the row.
		kept, repeats, err = smDistinctFiles(ctx, targetFiles)
		if err == nil && repeats > 0 {
			theirs = database.ComputeBookRuntime(nil, kept)
			r.Evidence = append(r.Evidence, fmt.Sprintf("%d file(s) of the target repeat the audio of another of its files", repeats))
		}
		mine, okMine := own.KnownSeconds()
		full, okFull := theirs.KnownSeconds()
		switch {
		case theirs.Source == database.RuntimeSourceNone:
			r.Evidence = append(r.Evidence, "the target has no file on record as present")
		case !okMine || !okFull:
			r.Risk = repairs.RiskReview
			r.Evidence = append(r.Evidence, "the length of this book or of the target is not fully known, so they were not compared")
		case mine*1000 < full*smMinRuntimePermille:
			return smHeld(r, smSkipShorter, fmt.Sprintf("this book has %d seconds of audio and the target %d, so it may be a part of it", mine, full)), nil
		default:
			r.Evidence = append(r.Evidence, fmt.Sprintf("%d seconds of audio against the target's %d", mine, full))
		}
	}
	if r.Class == smClassOwnGroup {
		r.Reason = "the mark leads to " + target.ID + ", an unlisted copy in this book's own version group; this book is the group's listed copy"
	} else {
		r.Reason = "the mark leads to " + chain.LastID() + ", which is " + map[bool]string{true: "in the trash", false: "gone"}[chain.LastState() == mcHopTrashed] +
			"; nothing live took this book's place"
	}
	r.Evidence = append(r.Evidence, "Audiobookshelf lists this book", onDisk)
	if len(files) > len(present) {
		r.Risk = repairs.RiskReview
		r.Evidence = append(r.Evidence, fmt.Sprintf("%d more file(s) are marked missing", len(files)-len(present)))
	}
	r.Proposed = map[string]string{staleMergeMarkField: ""}
	r.Fingerprint = smFingerprint(&r)
	return r, nil
}

func smPresent(files []database.BookFile) []database.BookFile {
	var out []database.BookFile
	for i := range files {
		if !files[i].Missing {
			out = append(out, files[i])
		}
	}
	return out
}

// smDistinctFiles drops every file whose audio is that of another file of the
// list, and says how many it dropped. A book that holds its tracks twice
// ("track_copy.mp3") is otherwise measured at twice its length. The encoded
// audio is compared, not the whole file: one of the two often had tags written
// since. Stored hashes are not used, they can be stale. Only files that share a
// size or a recorded length with another are read.
func smDistinctFiles(ctx context.Context, files []database.BookFile) (kept []database.BookFile, repeats int, err error) {
	sizes := make([]int64, len(files))
	lengths := make([]int, len(files)) // 0 is not measured
	bySize, byLength := map[int64]int{}, map[int]int{}
	for i := range files {
		info, err := os.Stat(files[i].FilePath)
		if err != nil {
			return nil, 0, err
		}
		sizes[i] = info.Size()
		bySize[sizes[i]]++
		if d := files[i].Duration; d != nil {
			lengths[i] = *d
			byLength[*d]++
		}
	}
	seen := map[string]bool{}
	for i := range files {
		if bySize[sizes[i]] > 1 || byLength[lengths[i]] > 1 {
			sum, err := audioutil.AudioHash(ctx, files[i].FilePath)
			if err != nil {
				return nil, 0, err
			}
			if seen[sum] {
				repeats++
				continue
			}
			seen[sum] = true
		}
		kept = append(kept, files[i])
	}
	return kept, repeats, nil
}

// smChainEnd is the last book the marks lead to, nil when it does not exist.
func smChainEnd(c mcChain) *database.Book {
	if len(c.Hops) == 0 {
		return nil
	}
	return c.Hops[len(c.Hops)-1].Book
}

// smOtherListed are the other listed books that are a copy of b by what the
// library itself records: a book on its chain of marks, or a member of the
// version group of b or of one of those books. Sorted.
func smOtherListed(store staleMergeReader, b *database.Book, chain mcChain) ([]string, error) {
	listed := database.ABSLibraryFilter()
	groups := map[string]bool{}
	var out []string
	note := func(x *database.Book) {
		if x.ID != b.ID && listed.Matches(x) {
			out = append(out, x.ID)
		}
	}
	addGroup := func(x *database.Book) {
		if g := mcDeref(x.VersionGroupID); g != "" {
			groups[g] = true
		}
	}
	addGroup(b)
	for _, h := range chain.Hops {
		if h.Book != nil {
			note(h.Book)
			addGroup(h.Book)
		}
	}
	for g := range groups {
		members, err := store.GetBooksByVersionGroup(g)
		if err != nil {
			return nil, fmt.Errorf("read version group %s: %w", g, err)
		}
		for i := range members {
			note(&members[i])
		}
	}
	out = mcUnique(out)
	sort.Strings(out)
	return out, nil
}

// smNoteSyncRedirect flags a book whose Audiobookshelf id forwards elsewhere.
func smNoteSyncRedirect(store any, r *repairs.Row) error {
	ids := database.AsSyncIdentityStore(store)
	if ids == nil {
		return nil
	}
	sid, ok, err := ids.GetSyncIDForBook(r.RowID)
	if err != nil {
		return fmt.Errorf("read the sync identity of %s: %w", r.RowID, err)
	}
	if !ok {
		return nil
	}
	item, err := ids.ResolveSyncItem(sid)
	if err != nil {
		return fmt.Errorf("resolve the sync identity of %s: %w", r.RowID, err)
	}
	if item != nil && item.SyncID != sid {
		r.Flags = append(r.Flags, smFlagSyncRedirect)
		r.Current["sync_redirect_to"] = item.CurrentBookID
	}
	return nil
}

// smFingerprint hashes the class, the hold and every displayed fact, which are
// all the inputs of the decision.
func smFingerprint(r *repairs.Row) string {
	keys := make([]string, 0, len(r.Current))
	for k := range r.Current {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := []string{r.RowID, r.Class, r.Skipped, r.SkipReason, r.Risk}
	for _, k := range keys {
		parts = append(parts, k+"="+r.Current[k])
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:])[:32]
}

func smSummary(rows []repairs.Row) string {
	classes, holds := map[string]int{}, map[string]int{}
	clear := 0
	for i := range rows {
		classes[rows[i].Class]++
		if rows[i].Skipped != "" {
			holds[rows[i].Skipped]++
		} else {
			clear++
		}
	}
	return fmt.Sprintf("%s: %d listed book(s) carry a merged mark; %d can be cleared; by class %s; held %s",
		staleMergeMarksFixerID, len(rows), clear, mcCounts(classes), mcCounts(holds))
}
