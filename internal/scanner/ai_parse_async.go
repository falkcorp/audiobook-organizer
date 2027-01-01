// file: internal/scanner/ai_parse_async.go
// guid: 5c5dc851-ad6d-4624-b836-a85e38ae5d02

package scanner

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	"github.com/falkcorp/audiobook-organizer/internal/books/aitypes"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/versionprimary"
)

// EnqueueAIParseFn hands a batch of books that need AI filename parsing to the
// operations queue instead of parsing them inline.
//
// Why this exists: until 2026-08-24 the AI phase ran synchronously at the end of
// every folder in ProcessBooksParallel. Each batch of 20 filenames is a round
// trip to an LLM with a 2s inter-batch delay, so on a library-sized scan the AI
// phase, not the file I/O, is what the scan spends its wall clock on -- and the
// scan holds the "library.scan" ConcurrencyKey the entire time. Moving the work
// to its own queued operation lets the scan finish at disk speed while the LLM
// work drains behind it.
//
// nil by default: internal/scanner has no dependency on the operations registry
// (that would be an import cycle), so internal/server sets this at startup. When
// it is nil -- unit tests, the CLI scanner, any embedder that never wires it --
// the scan keeps the old inline behaviour and nothing changes.
//
// Guarded by enqueueAIParseMu rather than being a bare global: it is written at
// server construction and read from every scan worker goroutine. The package
// already has this exact pattern for the store (pkgStoreMu / SetStore) for the
// same reason.
var (
	enqueueAIParseMu sync.RWMutex
	enqueueAIParseFn func(ctx context.Context, books []AIParseCandidate) error
)

// SetEnqueueAIParse wires (or with nil, unwires) the queue hook. It returns the
// previous value so a caller that installs a hook can restore it -- the test
// binary constructs many servers, and without a restore the last one to run
// leaves a torn-down registry wired for everything after it.
func SetEnqueueAIParse(fn func(ctx context.Context, books []AIParseCandidate) error) func(ctx context.Context, books []AIParseCandidate) error {
	enqueueAIParseMu.Lock()
	defer enqueueAIParseMu.Unlock()
	prev := enqueueAIParseFn
	enqueueAIParseFn = fn
	return prev
}

// EnqueueAIParseWired reports whether a queue is wired. Exported so the server
// package can assert its own registration actually took effect: an unwired hook
// is not an error anywhere, it just silently reverts scans to blocking on the
// LLM inline.
func EnqueueAIParseWired() bool {
	return getEnqueueAIParse() != nil
}

func getEnqueueAIParse() func(ctx context.Context, books []AIParseCandidate) error {
	enqueueAIParseMu.RLock()
	defer enqueueAIParseMu.RUnlock()
	return enqueueAIParseFn
}

// AIParseCandidate is one book as it rides in the operation's params.
//
// It carries the database row ID, and that is the whole point. The first cut of
// this keyed on FilePath, which does not survive the gap between enqueue and
// run: OrganizeOneBook sends every book under RootDir -- i.e. every book in a
// normal library scan -- through ReOrganizeInPlace, which is a true
// safeRename. By the time the queued batch ran, the path in its params named
// nothing, GetBookByFilePath returned no row, and the parse was discarded with
// no error and no log line. An ID survives both the rename and the
// copy-and-demote that CreateOrganizedVersion does.
//
// The field set is measured, not assumed: ai_batch_phase.go reads FilePath,
// Title, Author, Series, Position, Narrator and Publisher, and the saver writes
// the same seven. A full Book would drag SegmentFiles and SegmentHashes into
// the params row -- megabytes of paths and hashes per batch that nothing on
// this path reads.
type AIParseCandidate struct {
	ID        string `json:"id"`
	FilePath  string `json:"file_path"`
	Title     string `json:"title,omitzero"`
	Author    string `json:"author,omitzero"`
	Series    string `json:"series,omitzero"`
	Position  int    `json:"position,omitzero"`
	Narrator  string `json:"narrator,omitzero"`
	Publisher string `json:"publisher,omitzero"`
}

// ErrAIParseEnqueueUnavailable is returned by enqueueAIParse when no queue has
// been wired. It is a signal to run inline, not a failure.
var ErrAIParseEnqueueUnavailable = errors.New("ai parse enqueue not configured")

// aiParseEnqueueChunk is how many books ride in one queued operation.
//
// This is deliberately larger than ai_batch_phase.go's batchSize of 20 (which is
// how many filenames go in one LLM prompt). One operation carries several
// prompts' worth of work so the queue does not fill with thousands of
// nearly-empty operations, which is the failure mode that made the v1 op tables
// unreadable. 200 books is roughly 10 LLM batches, i.e. a few minutes of work
// per operation -- coarse enough to be cheap, fine enough to stay resumable and
// to show real progress in the UI.
const aiParseEnqueueChunk = 200

// enqueueAIParse hands the AI candidates to the queue in chunks.
//
// It resolves each candidate to its database row ID here, while the scan's paths
// are still live -- this runs inside ProcessBooksParallel, and AutoOrganizeFn
// (which renames files) does not run until after it returns. A candidate with no
// row is DROPPED rather than queued with an empty ID: saveBookToDatabase returns
// early without creating a row for a file that duplicates an already
// version-linked book, and there is nothing for the batch to write to.
//
// It returns the number of LEADING candidates it successfully queued. A
// candidate list longer than one chunk becomes several operations, and an
// enqueue failure part-way through leaves the earlier chunks queued -- they are
// already accepted work and cannot be recalled. Returning the boundary lets the
// caller fall back to inline parsing for the remainder ONLY, instead of
// re-parsing books that are already sitting in the queue and paying for every
// one of them twice at the LLM.
func enqueueAIParse(ctx context.Context, books []Book, candidates []int, scanLog logger.Logger) (int, error) {
	enqueue := getEnqueueAIParse()
	if enqueue == nil {
		return 0, ErrAIParseEnqueueUnavailable
	}
	store := getStore()
	if store == nil {
		return 0, ErrAIParseEnqueueUnavailable
	}

	queued := 0
	noRow := 0
	batch := make([]AIParseCandidate, 0, aiParseEnqueueChunk)
	// pending counts candidate-list positions consumed into the current batch,
	// including any dropped below, so `queued` stays an index into `candidates`
	// rather than a count of books.
	pending := 0
	flush := func() error {
		if len(batch) > 0 {
			if err := enqueue(ctx, batch); err != nil {
				return err
			}
			scanLog.Info("queued %d book(s) for background AI filename parsing", len(batch))
			batch = make([]AIParseCandidate, 0, aiParseEnqueueChunk)
		}
		queued += pending
		pending = 0
		return nil
	}

	for _, idx := range candidates {
		pending++
		if idx < 0 || idx >= len(books) {
			continue
		}
		row, err := store.GetBookByFilePath(books[idx].FilePath)
		if err != nil || row == nil {
			noRow++
			continue
		}
		batch = append(batch, aiParseCandidate(row.ID, books[idx]))
		if len(batch) >= aiParseEnqueueChunk {
			if err := flush(); err != nil {
				return queued, err
			}
		}
	}
	if err := flush(); err != nil {
		return queued, err
	}
	if noRow > 0 {
		scanLog.Warn("AI parse: %d of %d candidate(s) had no database row and were not queued", noRow, len(candidates))
	}
	return queued, nil
}

// aiParseCandidate strips a Book down to what the AI phase actually reads and
// writes, which is measured rather than assumed: ai_batch_phase.go touches
// FilePath, Title, Author, Series, Position, Narrator and Publisher, and
// saveAIFieldsToPrimary touches the same seven plus Year.
//
// Year is deliberately NOT carried, and that is not an oversight to "fix" for
// symmetry with Position. Position is a real input: the scan derives it from
// tags and the filename before the AI phase runs. Year is an output only: the
// scan has no year source, so the model is the only thing that sets it, inside
// runAIBatchPhase. A candidate Year field would serialize a permanent zero into
// every params row.
//
// This bounds the operation's params row. A Book carries SegmentFiles and
// SegmentHashes, so a batch of segment-heavy multi-file books would serialize
// multiple megabytes of paths and hashes into a single op row -- none of which
// any code on this path reads. Carrying them would also make the params blob a
// second, stale copy of data the scan already wrote.
func aiParseCandidate(id string, b Book) AIParseCandidate {
	return AIParseCandidate{
		ID:        id,
		FilePath:  b.FilePath,
		Title:     b.Title,
		Author:    b.Author,
		Series:    b.Series,
		Position:  b.Position,
		Narrator:  b.Narrator,
		Publisher: b.Publisher,
	}
}

// book renders the candidate as the Book the AI phase mutates in place.
func (c AIParseCandidate) book() Book {
	return Book{
		FilePath:  c.FilePath,
		Title:     c.Title,
		Author:    c.Author,
		Series:    c.Series,
		Position:  c.Position,
		Narrator:  c.Narrator,
		Publisher: c.Publisher,
	}
}

// RunAIParseForBooks parses a queued batch of books and saves what it filled in.
//
// This is the operation handler's entry point. It builds its own parser from the
// live config rather than inheriting one from the scan, so a batch that sits in
// the queue across a config change uses the backend that is configured when it
// actually runs.
//
// With no books it asks again about the books owed a parse (ai_parse_owed.go).
//
// Returns nil when AI parsing is disabled: a queued batch that arrives after the
// operator turned AI off is not an error, it is work that no longer needs doing.
func RunAIParseForBooks(ctx context.Context, cands []AIParseCandidate, scanLog logger.Logger) (AIPhaseSummary, error) {
	owedRun, owedLeft := len(cands) == 0, 0
	parser, enabled := newAIParser(scanLog)
	if owedRun {
		store := getStore()
		if !enabled || store == nil {
			return AIPhaseSummary{Owed: true, Disabled: !enabled}, nil
		}
		var err error
		if cands, owedLeft, err = loadOwedAIParse(store, aiParseOwedPerRun, scanLog); err != nil {
			return AIPhaseSummary{Owed: true}, err
		}
		if len(cands) == 0 {
			return AIPhaseSummary{Owed: true, BooksOwed: owedLeft}, nil
		}
	}
	if !enabled {
		scanLog.Info("AI parse batch of %d book(s) skipped: AI parsing is not enabled", len(cands))
		return AIPhaseSummary{BooksNominated: len(cands), Disabled: true}, nil
	}

	// The AI phase mutates Book values in place, so build the slice once and
	// key the row IDs off the element ADDRESSES. Keying off FilePath would
	// reintroduce, one layer down, exactly the path-identity assumption that
	// carrying an ID exists to remove.
	books := make([]Book, len(cands))
	idByBook := make(map[*Book]string, len(cands))
	candidates := make([]int, len(cands))
	for i := range cands {
		books[i] = cands[i].book()
		idByBook[&books[i]] = cands[i].ID
		candidates[i] = i
	}

	save := func(ctx context.Context, b *Book) (string, error) {
		return saveAIFieldsLocked(ctx, idByBook[b], b)
	}
	summary := runAIBatchPhase(ctx, parser, books, candidates, scanLog, save)
	summary.Owed = owedRun
	settleAIParse(ctx, cands, &summary, scanLog)
	summary.BooksOwed += owedLeft
	return summary, nil
}

// runInlineAIParse is the AI phase of a scan with no queue to hand its
// candidates to. Like the queued run, it records the books it got no answer for.
func runInlineAIParse(ctx context.Context, parser aiBatchParser, books []Book, candidates []int, scanLog logger.Logger) AIPhaseSummary {
	cands := make([]AIParseCandidate, len(books))
	for _, idx := range candidates {
		cands[idx] = aiParseCandidate(books[idx].createdRowID, books[idx])
	}
	summary := runAIBatchPhase(ctx, parser, books, candidates, scanLog, saveBookAndReportPath)
	settleAIParse(ctx, cands, &summary, scanLog)
	return summary
}

// saveAIFieldsToPrimary writes what the AI filled in, and nothing else.
//
// The inline AI phase saves through saveBookToDatabase, and that is correct
// there: it runs inside the scan, on a freshly-walked book, before anything has
// organized it. Neither assumption survives the move to a queued operation, and
// both fail silently:
//
//   - WRONG ROW. saveBookToDatabase keys on FilePath. The scan's AutoOrganizeFn
//     (scanner/service.go:526) runs strictly after ProcessBooksParallel returns,
//     and organize COPIES: CreateOrganizedVersion makes a new row primary and
//     demotes the source to IsPrimaryVersion=false / organized_source, leaving
//     the source row sitting at exactly the path this batch carries. So a
//     path-keyed write lands on the demoted row while the primary -- the record
//     the UI shows -- keeps the empty field. CreateOrganizedVersion snapshots
//     Title/AuthorID/SeriesID/Narrator at creation, so it cannot pick the value
//     up afterwards either.
//
//   - WRONG SIDE EFFECTS. saveBookToDatabase is the full scan write path: dedup,
//     version grouping, path normalization, the RootDir-gated primary branch.
//     Re-running all of it minutes later, on a stale path, for the sake of a
//     title string is not an update, it is a second import.
//
// The blast radius is narrower than it looks, and worth stating so nobody
// "simplifies" this back: organize DEFERS books with no resolvable author
// (organizer/service.go:708), so the candidates nominated for an empty Title or
// Author are still unorganized when the batch runs and would have been fine. The
// ones that bite are candidates that already had a good author and were
// nominated for an empty Series -- those organize immediately.
//
// So this resolves the row fresh, follows the version group to its primary, and
// UpdateBooks only the fields that are still empty there.
//
// held says which books the caller has locked: a resolved row outside them is
// refused with errAINeedsBook before anything is written. Nil skips the check.
func saveAIFieldsToPrimary(_ context.Context, id string, book *Book, held func(string) bool) (string, error) {
	store := getStore()
	if store == nil {
		return "", errors.New("no store configured")
	}

	var row *database.Book
	var err error
	if id != "" {
		row, err = store.GetBookByID(id)
		if err != nil {
			return "", fmt.Errorf("look up book %s: %w", id, err)
		}
	}
	if row == nil {
		// No ID (an inline caller) or the row was deleted under it. Fall back to
		// the path, which still works for the inline phase and for anything the
		// organizer has not touched.
		row, err = store.GetBookByFilePath(book.FilePath)
		if err != nil {
			return "", fmt.Errorf("look up %s: %w", book.FilePath, err)
		}
	}
	if row == nil {
		// The scan normalizes a multi-file book's row to its parent directory,
		// so a batch queued with a segment path finds nothing here. Same
		// recovery the scan itself uses.
		if recovered := recoverNormalizedBookPath(book.FilePath); recovered != "" {
			row, err = store.GetBookByFilePath(recovered)
			if err != nil {
				return "", fmt.Errorf("look up recovered path %s: %w", recovered, err)
			}
		}
	}
	if row == nil {
		// The row can legitimately be gone by the time the batch runs (deleted,
		// merged by dedup), so this is not an error -- but it is not nothing
		// either. Logged because the previous version returned a bare nil here,
		// which made a systematic resolution failure across every book in every
		// batch look exactly like a library where nothing needed writing.
		aiParseLog.Warn("AI parse: no row for %s (id %q); parse discarded", book.FilePath, id)
		return "", nil
	}

	target, verr := primaryVersionOf(store, row)
	if verr != nil {
		// Deliberately not fatal: writing to the row we have is better than
		// dropping the parse. Logged so a systematic failure is visible as
		// something other than metadata quietly landing on demoted rows.
		aiParseLog.Warn("AI parse: could not resolve the primary version for %s (%v); writing to the row as found, which may be a demoted organized_source", book.FilePath, verr)
	}
	if target != nil {
		row = target
	}
	if held != nil && !held(row.ID) {
		return "", &errAINeedsBook{id: row.ID}
	}

	// A user lock beats "still empty". A blank the user locked is a deliberate
	// blank, and a field the user set that the AI also filled is theirs. Same
	// fail-closed adapter the rescan overlay uses: if the locks cannot be read,
	// every lockable column is treated as locked and the parse is left unapplied
	// (the row's path is still stamped -- it was attempted).
	lockedKeys, locksOK := lockedFieldsForBook(store, row.ID)
	if !locksOK {
		aiParseLog.Warn("AI parse: could not read field locks for %s; leaving every lockable field alone", row.ID)
	}
	locks := database.NewFieldLocks(row.ID, lockedKeys)

	// before is the row as read; the gap-fills below are decided against it and
	// staged on row, then re-applied onto a FRESH copy inside ModifyBook (see
	// the write at the end), so nothing staged here is a write yet.
	before, snapErr := database.SnapshotBook(row)
	if snapErr != nil {
		return "", snapErr
	}

	changed := false
	if row.Title == "" && book.Title != "" && !locks.Locked(database.FieldKeyTitle) {
		row.Title = book.Title
		changed = true
	}
	// authorIDs is a multi-author credit's every author, the first being the
	// primary; the co-authors are credited after the write.
	var authorIDs []int
	if (row.AuthorID == nil || *row.AuthorID == 0) && book.Author != "" && !locks.Locked(database.FieldKeyAuthorName) {
		ids, aerr := resolveAuthorIDs(book.Author)
		if aerr != nil {
			return "", fmt.Errorf("resolve author %q: %w", book.Author, aerr)
		}
		if len(ids) > 0 {
			authorIDs = ids
			row.AuthorID = &ids[0]
			changed = true
		}
	}
	if row.SeriesID == nil && book.Series != "" && !locks.Locked(database.FieldKeySeriesName) {
		seriesID, seriesPos, serr := resolveSeriesID(book.Series, book.Author, row.AuthorID)
		if serr != nil {
			return "", fmt.Errorf("resolve series %q: %w", book.Series, serr)
		}
		if seriesID != nil {
			row.SeriesID = seriesID
			changed = true
			// The LLM's own position wins; the number stripped out of the series
			// name fills the gap when it had none. Either way it is only written
			// into an EMPTY sequence -- a sequence the row already carries came
			// from somewhere with more context than a regex over a name.
			//
			// 🔑 `book.Position > 0` was part of this condition before the merge
			// with #3054 and is deliberately GONE, not lost: the position no
			// longer comes only from the model. seriesPos carries the number
			// stripped out of the series name, so requiring book.Position > 0
			// here would silently discard it in exactly the case this change
			// exists to fix. `pos > 0` below still gates the write.
			if row.SeriesSequence == nil && !locks.Locked(database.FieldKeySeriesPosition) {
				pos := book.Position
				if pos <= 0 {
					pos = seriesPos
				}
				if pos > 0 && (isBlankPtr(row.SeriesPositionRaw) || samePosition(row.SeriesPositionRaw, pos)) {
					row.SeriesSequence = &pos
				}
			}
		}
	}
	if isBlankPtr(row.Narrator) && book.Narrator != "" && !locks.Locked(database.FieldKeyNarrator) {
		n := book.Narrator
		row.Narrator = &n
		changed = true
	}
	if isBlankPtr(row.Publisher) && book.Publisher != "" && !locks.Locked(database.FieldKeyPublisher) {
		pub := book.Publisher
		row.Publisher = &pub
		changed = true
	}
	// Release year is a gap-fill, the same rule as the series position: written
	// only into an EMPTY audiobook_release_year the user has not locked, never
	// over a year the row already has. Same column and lock key the single-book
	// ParseAudiobook handler writes.
	if !hasReleaseYear(row) && book.Year != 0 && !locks.Locked(database.FieldKeyAudiobookReleaseYear) {
		if plausibleAIYear(book.Year, time.Now()) {
			y := book.Year
			row.AudiobookReleaseYear = &y
			changed = true
		} else {
			aiParseLog.Debug("AI parse: ignoring implausible year %d for %s", book.Year, row.ID)
		}
	}

	// The row's CURRENT path is what gets stamped into the scan cache, not the
	// one the params carried -- organize may have renamed the file since. An
	// unchanged row still returns its path: a book the LLM had nothing to say
	// about has still been ATTEMPTED, and must stop being re-read.
	if !changed {
		return row.FilePath, nil
	}

	// The write goes onto a FRESH copy under the book's lock, not a whole-row
	// UpdateBook of the copy read above: that would revert every field another
	// writer committed while the author/series were resolved. Each field the AI
	// filled is copied only if it is STILL empty on the fresh row -- a gap
	// another writer filled meanwhile is theirs.
	updated, uerr := modifyBookRecorded(row.ID, aiParseHistorySource(book.AIConfidence), func(fresh *database.Book) error {
		wrote := false
		if before.Title == "" && row.Title != "" && fresh.Title == "" {
			fresh.Title, wrote = row.Title, true
		}
		if isBlankID(before.AuthorID) && !isBlankID(row.AuthorID) && isBlankID(fresh.AuthorID) {
			fresh.AuthorID, wrote = row.AuthorID, true
		}
		if before.SeriesID == nil && row.SeriesID != nil && fresh.SeriesID == nil {
			fresh.SeriesID, wrote = row.SeriesID, true
		}
		// The position belongs to the series it was resolved with: only filled
		// when the fresh row carries that same series.
		if before.SeriesSequence == nil && row.SeriesSequence != nil && fresh.SeriesSequence == nil &&
			row.SeriesID != nil && fresh.SeriesID != nil && *fresh.SeriesID == *row.SeriesID {
			fresh.SeriesSequence, wrote = row.SeriesSequence, true
		}
		if isBlankPtr(before.Narrator) && !isBlankPtr(row.Narrator) && isBlankPtr(fresh.Narrator) {
			fresh.Narrator, wrote = row.Narrator, true
		}
		if isBlankPtr(before.Publisher) && !isBlankPtr(row.Publisher) && isBlankPtr(fresh.Publisher) {
			fresh.Publisher, wrote = row.Publisher, true
		}
		if !hasReleaseYear(before) && hasReleaseYear(row) && !hasReleaseYear(fresh) {
			fresh.AudiobookReleaseYear, wrote = row.AudiobookReleaseYear, true
		}
		if !wrote {
			return database.ErrSkipBookWrite
		}
		return nil
	})
	if uerr != nil {
		return "", uerr
	}
	if updated != nil {
		creditScannedAuthors(store, updated.ID, updated.AuthorID, authorIDs)
		return updated.FilePath, nil
	}
	// Deleted between the read and the write: nothing to fill, but the book
	// was still attempted, so its path is still stamped.
	aiParseLog.Warn("AI parse: book %s deleted before the write; parse discarded", row.ID)
	return row.FilePath, nil
}

// aiParseMaxLockGrowths bounds how often saveAIFieldsLocked re-takes a lock
// set that turned out to miss the row the save resolved.
const aiParseMaxLockGrowths = 4

// aiParseLockMaxGroup caps the version group locked with a book, as the scan
// caps its own (scanLockMaxGroup): a larger group locks the book alone.
const aiParseLockMaxGroup = 32

// errAINeedsBook is saveAIFieldsToPrimary's answer when the row it resolved (the
// path fallback, or the group's primary) is not among the books held: the
// caller re-takes the lock with it and saves again.
type errAINeedsBook struct{ id string }

func (e *errAINeedsBook) Error() string {
	return fmt.Sprintf("AI parse: the save resolved book %s, which is not locked", e.id)
}

// aiParseLockSet is the books a queued AI parse of id may write: the book and
// its version group (the save writes the group's primary). A read error or an
// oversized group locks the book alone.
func aiParseLockSet(store scanBookLookup, id string) []string {
	if id == "" || store == nil {
		return booklock.Set(id)
	}
	ids := []string{id}
	b, err := store.GetBookByID(id)
	if err != nil || b == nil || b.VersionGroupID == nil || *b.VersionGroupID == "" {
		return ids
	}
	members, err := store.GetBooksByVersionGroup(*b.VersionGroupID)
	if err != nil || len(members) > aiParseLockMaxGroup {
		return ids
	}
	for _, m := range members {
		ids = append(ids, m.ID)
	}
	return booklock.Set(ids...)
}

// saveAIFieldsLocked is the queued AI parse's save (books.library.ai-parse):
// saveAIFieldsToPrimary under the lock (internal/booklock) of every book it
// may write, taken before the row is read. A save that resolves a row outside
// the set (found by path, or a primary that joined the group meanwhile)
// releases, re-takes the set with that row and saves again; never two holds
// at once. The kind declares PerItem(books) on this.
func saveAIFieldsLocked(ctx context.Context, id string, book *Book) (string, error) {
	want := aiParseLockSet(getStore(), id)
	for range aiParseMaxLockGrowths {
		release, err := booklock.Hold(ctx, want...)
		if err != nil {
			return "", fmt.Errorf("lock book %s: %w", id, err)
		}
		held := func(bid string) bool { return slices.Contains(want, bid) }
		stamp, err := saveAIFieldsToPrimary(ctx, id, book, held)
		release()
		var need *errAINeedsBook
		if !errors.As(err, &need) {
			return stamp, err
		}
		want = booklock.Set(append(want, aiParseLockSet(getStore(), need.id)...)...)
	}
	return "", fmt.Errorf("AI parse: book %s: the books it writes kept changing while they were being locked", id)
}

// isBlankID treats a nil ID and a zero ID as equally unset, the same test the
// author gap-fill above applies.
func isBlankID(id *int) bool {
	return id == nil || *id == 0
}

// aiParseLog is the logger for the queued path's own diagnostics -- the ones
// that must be visible even when no scan is running.
var aiParseLog = logger.New("ai_parse")

// isBlankPtr treats a nil pointer and a pointer to "" as equally empty. Both
// occur: the extractor writes a pointer to the empty string when a tag is
// present but blank.
func isBlankPtr(s *string) bool {
	return s == nil || strings.TrimSpace(*s) == ""
}

// hasReleaseYear reports whether the row already carries a release year. A nil
// pointer and a pointer to 0 (or less) both count as empty, the same test every
// year reader in the tree applies (organizer/rename.go, audiobooks/helpers.go,
// metafetch/service_writeback.go all check `!= nil && > 0`). No other legacy
// sentinel exists: nothing in the tree writes 9999 or -1 for a year.
func hasReleaseYear(row *database.Book) bool {
	return row.AudiobookReleaseYear != nil && *row.AudiobookReleaseYear > 0
}

// aiYearFloor is the lowest year the AI parse may record. The lenient numeric
// decoder (#3352) accepts any year >= 1, so without this floor a stray track
// number or a "1" parsed out of "Book 1" would be saved as a year.
const aiYearFloor = 1000

// plausibleAIYear bounds the model's year to aiYearFloor..now+1. Inside that
// range the year is taken as the model returned it. The model sometimes returns
// a copyright or original-recording year rather than the audiobook release
// year; nothing here can tell those apart, and the gap-fill rule (never
// overwrite, respect locks) is what limits the damage.
func plausibleAIYear(y int, now time.Time) bool {
	return y >= aiYearFloor && y <= now.Year()+1
}

// primaryVersionOf returns the member of row's version group that the UI shows
// as its primary, or nil when that is row itself or row is in no group.
//
// The member is versionprimary.Incumbent: an Electable member flagged true,
// else the ONE Electable member whose flag is nil. Until 2026-10-01 this read
// an explicit true only, so a group whose primary carried a nil flag (which
// every visibility path reads as primary) had "no primary" here and the parse
// landed on the demoted sibling; it also redirected to a trashed member
// flagged true (visibility audit 2026-10-01 §3 #6). A group with no such
// member, or two nil-flag members, returns nil and the caller writes to its
// own row rather than guessing.
//
// A group it cannot read is returned as an ERROR, not as a silent nil. Failing
// open is still the right call -- skipping the write loses the update too -- but
// it must not be silent: `row` in that case is the demoted organized_source row,
// so a failure here writes the AI fields somewhere the UI never shows them, and
// that is precisely the bug this function exists to prevent. A transient store
// read error would otherwise reinstate it with a successful UpdateBook and
// nothing anywhere saying so.
func primaryVersionOf(store scanBookLookup, row *database.Book) (*database.Book, error) {
	if row.VersionGroupID == nil || *row.VersionGroupID == "" {
		return nil, nil
	}
	// A live row flagged true is its group's primary: skip the group read, so
	// the caller keeps the fresh row it holds.
	if row.IsPrimaryVersion != nil && *row.IsPrimaryVersion && !row.IsSoftDeleted() {
		return nil, nil
	}
	members, err := store.GetBooksByVersionGroup(*row.VersionGroupID)
	if err != nil {
		return nil, fmt.Errorf("read version group %s: %w", *row.VersionGroupID, err)
	}
	// Merge-survivor liveness: a read error counts as alive, so the loser
	// stays out (the same convention as versionprimary's own store check).
	alive := func(id string) bool {
		b, gerr := store.GetBookByID(id)
		if gerr != nil {
			return true
		}
		return b != nil && !b.IsSoftDeleted()
	}
	inc := versionprimary.Incumbent(members, alive)
	if inc == nil || inc.ID == row.ID {
		return nil, nil
	}
	return inc, nil
}

// AIParser is what the scanner's AI phase needs from books' AI layer
// (*aicall.Layer): whether AI parsing is on, and batch filename parsing.
type AIParser interface {
	IsEnabled() bool
	ParseBatch(ctx context.Context, filenames []string) ([]*aitypes.ParsedMetadata, error)
}

var (
	aiParserMu sync.RWMutex
	aiParser   AIParser
)

// SetAIParser installs (or, with nil, clears) the AI layer the scan and the
// queued library.ai-parse operation parse through. The server installs books'
// aicall.Layer, which reaches every configured endpoint through core's AI
// router: endpoint choice, failover, per-endpoint concurrency and the
// local/cloud order are the router's, not the scanner's.
func SetAIParser(p AIParser) {
	aiParserMu.Lock()
	defer aiParserMu.Unlock()
	aiParser = p
}

func currentAIParser() AIParser {
	aiParserMu.RLock()
	defer aiParserMu.RUnlock()
	return aiParser
}

// newAIParser returns the installed parser, wrapped so its results survive a
// restart (see ai_parse_journal.go). The inline scan path and the queued
// library.ai-parse operation both build theirs here, so they cannot diverge.
//
// enable_ai_parsing still gates it (the layer's IsEnabled reads it live), so a
// batch queued before the operator turned AI off is skipped, not sent.
func newAIParser(scanLog logger.Logger) (aiBatchParser, bool) {
	p := currentAIParser()
	if p == nil || !p.IsEnabled() {
		return nil, false
	}
	return withParseJournal(p, getStore(), scanLog), true
}

// saveBookAndReportPath adapts the inline scan's saveBook to the phase's saver
// signature. The inline path runs before AutoOrganizeFn, so the book's own
// FilePath is still the row's path and is the right thing to stamp.
//
// It is a second merge of the same row, so it runs under the per-book scan
// lock like the main pass (saveBookUnderScanLock), and the merge keeps any
// field another writer -- a user's apply -- changed since the main pass wrote
// the row.
func saveBookAndReportPath(ctx context.Context, book *Book) (string, error) {
	saved, err := saveBookUnderScanLock(ctx, book, saveBook)
	if err == nil && !saved {
		// Files gone since the main pass: nothing saved, nothing to stamp.
		return "", nil
	}
	if err != nil {
		if isSaveSkip(err) {
			// Not this book's files, or blocked content (the worker withdraws such books from the
			// candidates, so this is the race where ownership changed between
			// the two saves). Nothing was saved, so nothing may be stamped:
			// the stamp would land on the owner.
			return "", nil
		}
		return "", err
	}
	return book.FilePath, nil
}
