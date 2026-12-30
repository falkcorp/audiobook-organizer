// file: internal/scanner/scan_book_lock.go
// guid: fe71f301-a85e-4dad-98df-b135676ab1a7

package scanner

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/scanlock"
)

// The scanner's half of the per-book lock (internal/scanlock). The worker in
// ProcessBooksParallel locks the book rows it is about to read and merge
// BEFORE the tag read, and holds them through the merge, the book_file rows,
// the chapters and the scan-cache stamp. An apply or write-back of the same
// book waits for it; an apply of any other book never does.
//
// Why the span starts before the tag read and not at the write: the merge
// overlays the tags the worker read onto the row as it stands at WRITE time.
// Locking only the write would still overlay pre-apply tag values onto a
// post-apply row -- the clobber this exists to stop.
//
// The lock is the book's whole lock (internal/booklock): its core ref
// books/books#<id> first, so a scan batch excludes another run's per-item
// work on the book (an item's ExclusiveRefs, a booklock hold) and another
// run's subjects, then its scan lock. The scanner takes the two halves
// itself, never waiting on one while holding the other, because its scan-lock
// half also waits for pending file work (LockSetIdle). Rows keyed by a book
// (its metadata_cache and ident: rows) are covered by that book's lock, which
// is what lets the scan kinds declare them PerItem. A row the scan creates is
// held from before it exists: its id is minted first (Book.newRowID) and is
// in every lock set.
//
// THE SCANNER NEVER WAITS FIRST. Round 0 only TRIES the lock; a book an apply
// is writing goes to the back of the chunk and the worker moves on. Each later
// round waits under ONE deadline shared by every book in it (scanLockWait from
// the round's start), not a fresh clock per book: the worker pool runs the
// round's books a few at a time, and per-book clocks started only when a book
// reached a worker would let a large deferred set wait scanLockWait times
// (books / workers) -- hours. A book still busy when its round's deadline has
// passed is recorded at once as a "busy" FileFailure (no further round), and
// the next scan picks it up.
// library.scan runs under the registry's progress watchdog, so an unbounded
// wait here would be a scan killed by an apply.

const (
	// scanLockMaxGroup caps how many version-group members the scanner locks
	// along with a row. Version groups are one book's versions (original,
	// library copy, a re-rip); a group past this size is bad data, and locking
	// all of it would make one scanned book contend with a whole cluster.
	scanLockMaxGroup = 32
	// scanLockRounds is the number of blocking rounds after round 0.
	scanLockRounds = 3
	// scanLockResolveTries bounds re-resolution when the lock set keeps
	// changing under the scanner (a row moved or was regrouped mid-acquire).
	scanLockResolveTries = 3
)

// scanLockWait bounds one deferred round (every book in it shares the
// deadline) and one AI-phase save. An apply holds its book across its whole
// file job (tag write + rename): 67s for a large multi-file book on
// 2026-09-30. A var so tests can shorten it.
var scanLockWait = 90 * time.Second

// scanLockBeatEvery is how often a scanner goroutine blocked on a book's lock
// reports progress while it waits. library.scan's only liveness signal to the
// registry watchdog is UpdateProgress, and a deferred round whose every worker
// is waiting on an apply reports nothing else for up to scanLockWait. A var so
// tests can shorten it.
var scanLockBeatEvery = 25 * time.Second

type scanBeatKey struct{}

// withScanBeat carries the run's progress beat to the lock waits:
// acquireScanBookLock runs in the worker and in the AI phase's save, neither
// of which has the run's logger in reach.
func withScanBeat(ctx context.Context, beat func(message string)) context.Context {
	return context.WithValue(ctx, scanBeatKey{}, beat)
}

func scanBeatFrom(ctx context.Context) func(string) {
	beat, _ := ctx.Value(scanBeatKey{}).(func(string))
	return beat
}

// lockSetIdleBeating is scanlock.Books.LockSetIdle with a progress beat every
// scanLockBeatEvery while it blocks. ctx supplies the beat (see
// withScanBeat); waitCtx bounds the wait.
func lockSetIdleBeating(ctx, waitCtx context.Context, ids []string, path string) (*scanlock.Hold, error) {
	var h *scanlock.Hold
	err := waitBeating(ctx, path, func() (err error) {
		h, err = scanlock.Books.LockSetIdle(waitCtx, ids)
		return err
	})
	return h, err
}

// coreBeating is booklock.Core (the books' core ref locks) with the same beat,
// bounded by waitCtx.
func coreBeating(ctx, waitCtx context.Context, ids []string, path string) (func(), error) {
	var release func()
	err := waitBeating(ctx, path, func() (err error) {
		release, err = booklock.Core(waitCtx, ids...)
		return err
	})
	return release, err
}

// waitBeating runs wait, reporting a progress beat every scanLockBeatEvery
// until it returns. ctx supplies the beat (see withScanBeat).
func waitBeating(ctx context.Context, path string, wait func() error) error {
	beat := scanBeatFrom(ctx)
	if beat == nil {
		return wait()
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		t := time.NewTicker(scanLockBeatEvery)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				beat("waiting for " + filepath.Base(path) + ": an apply or write-back is writing it")
			}
		}
	})
	err := wait()
	close(stop)
	wg.Wait()
	return err
}

// Process-wide counters; ProcessBooksParallel reports each run's delta.
var (
	scanLockGroupCapped   atomic.Int64 // version groups too large to lock whole
	scanLockVanishedCount atomic.Int64 // books skipped: files gone by the time the lock was held
	scanLockRequeuedCount atomic.Int64 // books sent to the back of the chunk (busy, or widened)
	scanLockGaveUpCount   atomic.Int64 // books left for the next scan after the bounded waits
	scanLockKeptFields    atomic.Int64 // columns kept because another writer changed them mid-scan
	// existing books whose file reads a different identity than the row
	// holds: recorded as a proposal, not written (scan_identity_hold.go)
	scanIdentityProposalsRecorded atomic.Int64
	scanLockGroupErrs             atomic.Int64 // version-group lookups that failed; the book was treated as busy
	// books left for the next scan because their version group could not be
	// read (a store error, not an apply holding them)
	scanLockUnreadableCount atomic.Int64
)

// scanLockLog reports lock-set resolution failures, which have no run logger
// in reach (resolveScanLockSet runs inside the worker and the AI phase).
var scanLockLog = logger.New("scanner.scanlock")

// FileFailureStageBusy: the scanner could not lock the book -- an apply was
// writing it for longer than the scanner will wait, or its version group could
// not be read so its lock set was unknown (the Reason says which). Nothing was
// read or written; the next scan picks it up.
const FileFailureStageBusy = "busy"

// errScanLockWiden is returned by saveBookToDatabase BEFORE any write when it
// discovers a row the worker does not hold (a content-hash duplicate, an
// organizer-ID relink target, a segment-vote owner, a row created
// concurrently). The worker releases everything and restarts the book with
// those rows pre-locked: adding a key while holding others could deadlock
// against an apply holding the new key (scanlock R1).
type errScanLockWiden struct{ ids []string }

func (e *errScanLockWiden) Error() string {
	return fmt.Sprintf("scan lock: book rows %v discovered mid-save; restarting the book with them locked", e.ids)
}

// requireHeld returns errScanLockWiden when ctx carries a scan hold that does
// not cover every id. With no hold on ctx (callers outside the scan worker:
// tests, the directory importer) it is a no-op.
func requireHeld(ctx context.Context, ids ...string) error {
	h := scanlock.HoldFrom(ctx)
	if h == nil {
		return nil
	}
	var missing []string
	for _, id := range ids {
		if id != "" && !h.Has(id) {
			missing = append(missing, id)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return &errScanLockWiden{ids: missing}
}

// requirePathRowHeld runs before a content-hash branch writes a version link
// onto the partner row. The create-if-absent step after it re-reads the path
// and restarts the book (errScanLockWiden) when a row appeared there that the
// worker does not hold -- but by then the branch has already linked the
// partner, and the restart leaves the partner in a group of one. Checking the
// path row here, before the write, restarts first. A lookup error aborts the
// save before any write for the same reason. No-op outside the scan worker.
func requirePathRowHeld(ctx context.Context, path string) error {
	if scanlock.HoldFrom(ctx) == nil {
		return nil
	}
	st := getStore()
	if st == nil {
		return nil
	}
	row, err := st.GetBookByFilePath(path)
	if err != nil {
		return fmt.Errorf("book lookup failed: %w", err)
	}
	if row == nil {
		return nil
	}
	return requireHeld(ctx, row.ID)
}

func asWiden(err error) (*errScanLockWiden, bool) {
	if w, ok := errors.AsType[*errScanLockWiden](err); ok {
		return w, true
	}
	return nil, false
}

// rowSnap is the value of every tag-derived column applyScannerFields may
// overlay, plus the row's FilePath, as the row stood when the scanner took its
// lock (before the tag read), or as the scanner itself last wrote it.
type rowSnap struct {
	Title, FilePath                                   string
	AuthorID, SeriesID, SeriesSequence                *int
	Narrator, Language, Publisher, ASIN, Description  *string
	WorkID, OpenLibraryID, HardcoverID, GoogleBooksID *string
}

func snapOf(b *database.Book) rowSnap {
	return rowSnap{
		Title: b.Title, FilePath: b.FilePath, AuthorID: b.AuthorID, SeriesID: b.SeriesID, SeriesSequence: b.SeriesSequence,
		Narrator: b.Narrator, Language: b.Language, Publisher: b.Publisher, ASIN: b.ASIN, Description: b.Description,
		WorkID: b.WorkID, OpenLibraryID: b.OpenLibraryID, HardcoverID: b.HardcoverID, GoogleBooksID: b.GoogleBooksID,
	}
}

func eqInt(a, b *int) bool    { return (a == nil) == (b == nil) && (a == nil || *a == *b) }
func eqStr(a, b *string) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }

// rememberRow records (or refreshes) the snapshot for a row. The scanner calls
// it when it locks the row and again after every write it makes to the row,
// so "changed since the scanner last saw it" never means "the scanner changed
// it" -- the AI-phase re-save must be able to overlay the main pass's values.
func (b *Book) rememberRow(row *database.Book) {
	if row == nil || row.ID == "" {
		return
	}
	if b.rowSnaps == nil {
		b.rowSnaps = map[string]rowSnap{}
	}
	b.rowSnaps[row.ID] = snapOf(row)
}

// mergeScannedKeepingForeignEdits is applyScannerFields plus the safety net:
// every tag-derived column whose current value differs from the scanner's
// snapshot was changed by ANOTHER writer after the scanner read the book, and
// keeps that writer's value. The lock stops applies from landing in that
// window; this covers writers that do not take it (maintenance ops, AI parse,
// the write-back batcher's tag write racing a non-scan path). It returns how
// many columns it kept. With no snapshot for the row it is applyScannerFields.
func mergeScannedKeepingForeignEdits(cur, scanned *database.Book, locked map[string]bool, snap *rowSnap) int {
	if snap == nil {
		applyScannerFields(cur, scanned, locked)
		return 0
	}
	eff := make(map[string]bool, len(locked)+8)
	maps.Copy(eff, locked)
	kept := 0
	mark := func(changed bool, key string) {
		if changed && !eff[key] {
			eff[key] = true
			kept++
		}
	}
	mark(cur.Title != snap.Title, database.FieldKeyTitle)
	mark(!eqInt(cur.AuthorID, snap.AuthorID), database.FieldKeyAuthorName)
	mark(!eqInt(cur.SeriesID, snap.SeriesID), database.FieldKeySeriesName)
	mark(!eqInt(cur.SeriesSequence, snap.SeriesSequence), database.FieldKeySeriesPosition)
	mark(!eqStr(cur.Narrator, snap.Narrator), database.FieldKeyNarrator)
	mark(!eqStr(cur.Language, snap.Language), database.FieldKeyLanguage)
	mark(!eqStr(cur.Publisher, snap.Publisher), database.FieldKeyPublisher)
	mark(!eqStr(cur.ASIN, snap.ASIN), database.FieldKeyASIN)
	mark(!eqStr(cur.Description, snap.Description), database.FieldKeyDescription)

	// The four columns with no lock key: remember and restore.
	work, ol, hc, gb := cur.WorkID, cur.OpenLibraryID, cur.HardcoverID, cur.GoogleBooksID
	// The row moved under the scan (an apply's rename, an organize repoint):
	// keep where it points now. The scanned path is where the file WAS when
	// the walk listed it, and the file-derived columns describe that file, so
	// the whole file identity (path, format, hash, size) stays as the mover
	// left it; the tag-derived columns still merge as above.
	pathMoved := cur.FilePath != snap.FilePath
	path, format, hash, size := cur.FilePath, cur.Format, cur.FileHash, cur.FileSize
	workChanged := !eqStr(work, snap.WorkID)
	olChanged := !eqStr(ol, snap.OpenLibraryID)
	hcChanged := !eqStr(hc, snap.HardcoverID)
	gbChanged := !eqStr(gb, snap.GoogleBooksID)

	applyScannerFields(cur, scanned, eff)
	if pathMoved {
		cur.FilePath, cur.Format, cur.FileHash, cur.FileSize = path, format, hash, size
		kept++
	}

	for _, c := range []struct {
		changed bool
		dst     **string
		v       *string
	}{{workChanged, &cur.WorkID, work}, {olChanged, &cur.OpenLibraryID, ol}, {hcChanged, &cur.HardcoverID, hc}, {gbChanged, &cur.GoogleBooksID, gb}} {
		if c.changed {
			*c.dst = c.v
			kept++
		}
	}
	return kept
}

// resolveScanLockSet returns the book rows the worker must hold for b: the row
// at its path, for a multi-file book also the row at its directory and the
// owner of its first segment (the holder, for a retired version's row), plus every member of each such row's version
// group (capped), plus any rows a previous attempt discovered mid-save, plus
// the id a row the save creates will get (Book.newRowID), which no row has yet.
//
// The version group is what lets an apply lock only its own book: the scanner
// reaching a protected book's library copy S locks {S, X} and so waits for an
// apply of the original X, and the scanner reaching X locks {X, S}.
//
// A failed version-group lookup is an error, and the caller treats the book as
// busy (FAIL CLOSED). Skipping the group would lock {S} without {X}, and the
// scanner could then merge S while an apply of X -- which locks only X -- is
// writing it: exactly the race the version-group widening closes. Busy costs
// one requeue, or a busy FileFailure and the next scan.
func resolveScanLockSet(b *Book) ([]string, map[string]*database.Book, error) {
	st := getStore()
	rows := map[string]*database.Book{}
	if st == nil {
		return nil, rows, nil
	}
	add := func(row *database.Book) {
		if row != nil && row.ID != "" {
			rows[row.ID] = row
		}
	}
	if r, err := st.GetBookByFilePath(b.FilePath); err == nil {
		add(r)
	}
	if len(b.SegmentFiles) > 1 {
		if r, err := st.GetBookByFilePath(filepath.Dir(b.FilePath)); err == nil {
			add(r)
		}
		// Unfiltered: a first segment only a retired version's row claims is
		// owned, for this scan's purposes, by the book the version is held
		// under. The scan reads that book's retired rows to decide the file is
		// not new (and a live-only lookup answers nil for it), so a retire into
		// or a purge of that book must not run under it.
		if bf, err := database.BookFileByPathIncludingRetired(st, b.SegmentFiles[0]); err == nil && bf != nil && bf.BookID != "" {
			if r, err := st.GetBookByID(bf.BookID); err == nil {
				add(r)
			}
		}
	}
	for _, id := range b.scanLockExtra {
		if _, ok := rows[id]; ok {
			continue
		}
		if r, err := st.GetBookByID(id); err == nil && r != nil {
			add(r)
		} else {
			// A row that vanished still gets its key: an apply may be
			// mid-rename on it.
			rows[id] = nil
		}
	}
	seen := map[string]bool{}
	for _, r := range rowValues(rows) {
		if r == nil || r.VersionGroupID == nil || *r.VersionGroupID == "" || seen[*r.VersionGroupID] {
			continue
		}
		seen[*r.VersionGroupID] = true
		members, err := st.GetBooksByVersionGroup(*r.VersionGroupID)
		if err != nil {
			scanLockGroupErrs.Add(1)
			scanLockLog.Warn("scan lock: version group %s of book %s could not be read (%v); treating %s as busy rather than locking it without its versions",
				*r.VersionGroupID, r.ID, err, b.FilePath)
			return nil, nil, fmt.Errorf("scan lock: version group %s: %w", *r.VersionGroupID, err)
		}
		if len(members) > scanLockMaxGroup {
			// Too many to lock whole. Still lock the members holding the SAME
			// content as this row -- a protected original and its library
			// copy -- because an apply or organize of the original acts on
			// the copy's files while holding only the original.
			scanLockGroupCapped.Add(1)
			ids := contentIDs(r)
			for i := range members {
				m := members[i]
				if _, ok := rows[m.ID]; ok || !sharesContent(ids, &m) {
					continue
				}
				rows[m.ID] = &m
			}
			continue
		}
		for i := range members {
			if _, ok := rows[members[i].ID]; !ok {
				m := members[i]
				rows[m.ID] = &m
			}
		}
	}
	ids := make([]string, 0, len(rows)+1)
	for id := range rows {
		ids = append(ids, id)
	}
	// The row the save may create, held from before it exists.
	if _, ok := rows[b.mintNewRowID()]; !ok {
		ids = append(ids, b.newRowID)
	}
	slices.Sort(ids)
	return ids, rows, nil
}

// mintNewRowID returns the id a row this scan creates for b is created under,
// minting it the first time (see Book.newRowID).
func (b *Book) mintNewRowID() string {
	if b.newRowID == "" {
		b.newRowID = ulid.Make().String()
	}
	return b.newRowID
}

// contentIDs is every content hash a row carries (FileHash,
// OriginalFileHash, OrganizedFileHash): the identities organizer.IsLibraryCopyOf
// matches an original to its library copy by.
func contentIDs(b *database.Book) map[string]bool {
	out := map[string]bool{}
	for _, h := range []*string{b.FileHash, b.OriginalFileHash, b.OrganizedFileHash} {
		if h != nil && *h != "" {
			out[*h] = true
		}
	}
	return out
}

func sharesContent(ids map[string]bool, b *database.Book) bool {
	for h := range contentIDs(b) {
		if ids[h] {
			return true
		}
	}
	return false
}

func rowValues(m map[string]*database.Book) []*database.Book {
	out := make([]*database.Book, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	return out
}

type scanLockOutcome int

const (
	scanLockHeld     scanLockOutcome = iota
	scanLockBusy                     // round 0: someone holds a row; requeue
	scanLockGaveUp                   // a bounded wait expired; record busy
	scanLockVanished                 // the book's files are gone; skip it
	scanLockCanceled                 // ctx canceled
	// the book's rows or version group could not be read, so its lock set is
	// unknown; it is NOT locked (fail closed) and nothing is held. The
	// returned error says why: a store failure, not an apply.
	scanLockUnreadable
)

// scanBookHold is the scanner's hold of one book's lock set: the core refs
// (booklock.TryCore / booklock.Core) and the scan locks.
type scanBookHold struct {
	scan *scanlock.Hold
	core func()
	ids  []string
}

// scannerHolds counts, by book id, the locks the scanner's own workers hold. The
// files of one large folder often belong to a few books, so the workers of one
// scan wait for each other there. Such a wait ends by itself: a worker never
// waits while it holds a book. It must not use up the time meant for an apply.
// On 2026-12-28 it did, and 64 files were put off as busy with no apply running.
var scannerHolds = struct {
	sync.Mutex
	n map[string]int
}{n: map[string]int{}}

func newScanBookHold(scan *scanlock.Hold, core func(), ids []string) *scanBookHold {
	scannerHolds.Lock()
	defer scannerHolds.Unlock()
	for _, id := range ids {
		scannerHolds.n[id]++
	}
	return &scanBookHold{scan: scan, core: core, ids: ids}
}

// heldByScanner reports that a scan worker holds one of ids now.
func heldByScanner(ids []string) bool {
	scannerHolds.Lock()
	defer scannerHolds.Unlock()
	return slices.ContainsFunc(ids, func(id string) bool { return scannerHolds.n[id] > 0 })
}

// Release lets go of the scan locks, then the core refs (the reverse of the
// order they were taken in).
func (h *scanBookHold) Release() {
	h.scan.Release()
	h.core()
	scannerHolds.Lock()
	defer scannerHolds.Unlock()
	for _, id := range h.ids {
		if scannerHolds.n[id]--; scannerHolds.n[id] <= 0 {
			delete(scannerHolds.n, id)
		}
	}
}

// acquireScanBookLock takes the lock set for b. Round 0 never waits. Rounds
// >= 1 first try, then wait until waitCtx's deadline -- the round's shared
// deadline, which may already have passed when the book reaches a worker; the
// book is then taken only if it is free right now. ctx is the scan's own
// context: its cancellation is scanLockCanceled, waitCtx expiring is
// scanLockGaveUp. The returned hold is nil unless the outcome is scanLockHeld;
// readErr is non-nil only with scanLockUnreadable.
//
// freshSnaps: the main pass is about to read the tags, so every held row's
// snapshot is retaken now. The AI-phase re-save passes false: its baseline is
// what the main pass last wrote (rememberRow), and a row another writer
// changed since then must keep that change. Rows with no snapshot yet get one.
func acquireScanBookLock(ctx, waitCtx context.Context, b *Book, round int, freshSnaps bool) (_ *scanBookHold, _ scanLockOutcome, readErr error) {
	for range scanLockResolveTries {
		ids, _, rerr := resolveScanLockSet(b)
		if rerr != nil {
			return nil, scanLockUnreadable, rerr
		}
		h, outcome := lockScanBookSet(ctx, waitCtx, ids, round, b.FilePath)
		if outcome != scanLockHeld {
			return nil, outcome, nil
		}
		// Re-resolve under the lock: an apply that held a row may have renamed
		// or regrouped it while we waited.
		again, rows, rerr := resolveScanLockSet(b)
		if rerr != nil {
			h.Release()
			return nil, scanLockUnreadable, rerr
		}
		if !subset(again, h.scan) {
			h.Release()
			if round == 0 {
				return nil, scanLockBusy, nil
			}
			continue
		}
		if filesVanished(b) {
			h.Release()
			return nil, scanLockVanished, nil
		}
		if freshSnaps {
			b.rowSnaps = nil
		}
		for _, id := range again {
			if _, have := b.rowSnaps[id]; !have {
				b.rememberRow(rows[id])
			}
		}
		return h, scanLockHeld, nil
	}
	return nil, scanLockGaveUp, nil
}

// lockScanBookSet takes ids' core refs, then their scan locks (idle: no
// pending file work), never waiting on one half while holding the other: a
// writer holding the core ref may be about to take the scan lock, and a
// pending file job may need the core ref before it clears its mark. Round 0
// only tries. A later round waits for the half it could not take, holding
// nothing, then tries the other, until waitCtx ends. While another scan worker
// holds one of the books it goes on waiting past that (scannerHolds).
func lockScanBookSet(ctx, waitCtx context.Context, ids []string, round int, path string) (*scanBookHold, scanLockOutcome) {
	// stop reports why a wait ended or a later round may not start one.
	stop := func() scanLockOutcome {
		if ctx.Err() != nil {
			return scanLockCanceled
		}
		return scanLockGaveUp
	}
	// more reports whether a later round may wait on, with a fresh wait when only
	// this scan is in the way.
	more := func() bool {
		if ctx.Err() != nil {
			return false
		}
		if waitCtx.Err() == nil {
			return true
		}
		if !heldByScanner(ids) {
			return false
		}
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, scanLockWait)
		context.AfterFunc(waitCtx, cancel)
		return true
	}
	// last is the one more try after the time is up: a worker may have let go
	// between the try and the look at who holds the book.
	last := false
	for {
		core, ok, err := booklock.TryCore(ctx, ids...)
		if err != nil {
			// A cancelled scan is not a failure worth a line per book.
			if ctx.Err() == nil {
				scanLockLog.Warn("scan lock: core ref locks of %s could not be tried: %v", path, err)
			}
			return nil, stop()
		}
		if !ok {
			if round == 0 {
				return nil, scanLockBusy
			}
			if !more() {
				if last || ctx.Err() != nil {
					return nil, stop()
				}
				last = true
				continue
			}
			if core, err = coreBeating(ctx, waitCtx, ids, path); err != nil {
				if waitCtx.Err() != nil && more() {
					continue
				}
				return nil, stop()
			}
		}
		if scan, ok := scanlock.Books.TryLockSetIdle(ids); ok {
			return newScanBookHold(scan, core, ids), scanLockHeld
		}
		core()
		if round == 0 {
			return nil, scanLockBusy
		}
		// Try first, THEN wait: with the shared deadline already past,
		// LockSetIdle's select could pick ctx.Done over a free key.
		if !more() {
			if last || ctx.Err() != nil {
				return nil, stop()
			}
			last = true
			continue
		}
		scan, err := lockSetIdleBeating(ctx, waitCtx, ids, path)
		if err != nil {
			if waitCtx.Err() != nil && more() {
				continue
			}
			return nil, stop()
		}
		if core, ok, err := booklock.TryCore(ctx, ids...); err == nil && ok {
			return newScanBookHold(scan, core, ids), scanLockHeld
		}
		scan.Release()
	}
}

// saveBookUnderScanLock is the AI phase's save: it runs after the worker has
// released the book, so it takes the lock again (bounded wait, holding
// nothing) and saves under it, restarting once if the save discovers a row it
// does not hold. saved is false when the book's files vanished; err is
// non-nil for a real save failure or the bounded wait expiring.
func saveBookUnderScanLock(ctx context.Context, book *Book, save func(context.Context, *Book) (*ownershipSkip, error)) (saved bool, err error) {
	for range 2 {
		wctx, cancel := context.WithTimeout(ctx, scanLockWait)
		hold, outcome, readErr := acquireScanBookLock(ctx, wctx, book, 1, false)
		cancel()
		switch outcome {
		case scanLockUnreadable:
			scanLockUnreadableCount.Add(1)
			return false, fmt.Errorf("scan lock: the version group of %s could not be read, so it was not saved; the next scan picks it up: %w", book.FilePath, readErr)
		case scanLockVanished:
			scanLockVanishedCount.Add(1)
			return false, nil
		case scanLockCanceled:
			return false, ctx.Err()
		case scanLockBusy, scanLockGaveUp:
			scanLockGaveUpCount.Add(1)
			return false, fmt.Errorf("scan lock: %s was held by an apply longer than %s; the next scan picks it up", book.FilePath, scanLockWait)
		}
		// The skip record is for the scan workers; this caller only needs the
		// errFileOwnedByOtherBook signal.
		_, serr := save(scanlock.WithHold(ctx, hold.scan), book)
		hold.Release()
		if w, ok := asWiden(serr); ok {
			book.scanLockExtra = append(book.scanLockExtra, w.ids...)
			continue
		}
		return serr == nil, serr
	}
	return false, fmt.Errorf("scan lock: %s: its rows kept changing while the AI-phase save tried to lock them", book.FilePath)
}

func subset(ids []string, h *scanlock.Hold) bool {
	for _, id := range ids {
		if !h.Has(id) {
			return false
		}
	}
	return true
}

// filesVanished reports whether the book's path, or any of its segment files,
// no longer exists. The walk listed them; an apply that renamed the book in
// the meantime moved them. Only a definite not-exist counts: any other stat
// error is left to the read path, which already records it.
func filesVanished(b *Book) bool {
	gone := func(p string) bool {
		_, err := os.Stat(p)
		return err != nil && errors.Is(err, os.ErrNotExist)
	}
	if gone(b.FilePath) {
		return true
	}
	return slices.ContainsFunc(b.SegmentFiles, gone)
}
