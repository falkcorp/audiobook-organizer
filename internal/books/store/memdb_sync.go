// file: internal/books/store/memdb_sync.go
// guid: a1b2c3d4-mema-aaaa-aaaa-000000000005

package store

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/hashicorp/go-memdb"

	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// Write-through helpers from PebbleStore → MemStore.
//
// Every helper funnels through memSync, which routes the write one of three
// ways depending on where startup is:
//
//   - memdb published        → apply immediately
//   - warmup still running   → record for replay just before memdb publishes
//     (memdb_pending.go — this is what stops writes
//     from vanishing during the warmup window)
//   - memdb disabled/failed  → drop; Pebble is authoritative and every read
//     falls back to it
//
// Errors from an individual helper are logged but do not propagate: Pebble
// remains the source of truth, and a memdb sync miss is recoverable by
// re-running WarmFromPebble on restart.
//
// The functions in this file intentionally mirror the shape of chai_sync.go
// so the call-site changes in Phase 2 are a one-line addition.

// memSync applies fn to the in-memory store, or records it for replay if the
// async warmup has not published memdb yet.
//
// INVARIANT: no write that succeeds in Pebble may be absent from the published
// memdb. This function is the only runtime mutation path into memdb, so it is
// also the only place that invariant can be broken — and it used to be:
//
//	if p.mem() == nil { return }
//
// silently dropped every write-through for the ~2 minutes warmup takes on a
// production-sized library, while the server was already serving and writing.
// Anything written in that window's tail was in Pebble but permanently missing
// from memdb. See memdb_pending.go for the full argument.
//
// The three states are decided under memPending.mu, which is also held across
// the publish, so a concurrent write is either recorded before the publish
// (replayed into it) or applied after it (memPtr already visible) — never
// neither.
func (p *PebbleStore) memSync(op string, fn func(txn memTxn) error) {
	p.memSyncWithStore(op, func(txn memTxn, _ *MemStore) error { return fn(txn) })
}

// memSyncWithStore is memSync for the rare op that must reach the MemStore
// itself -- specifically to call recordLostRows when it discovers it cannot
// reload rows it is about to replace.
//
// It cannot be done by capturing p.mem() at the call site: during warmup the op
// is BUFFERED and replayed later against a MemStore that does not exist yet, so
// a captured pointer is nil (loss silently dropped) or stale (loss recorded on
// a store nobody reads). The MemStore that actually applies the op is the only
// correct target, and only applyMemSync knows which one that is.
//
// It reports what became of the write (memSyncOutcome), which memSyncListing uses
// to decide whether the listing generation must move.
func (p *PebbleStore) memSyncWithStore(op string, fn func(txn memTxn, m *MemStore) error) memSyncOutcome {
	p.memPending.mu.Lock()
	if p.memPending.state == memPendingBuffering {
		if len(p.memPending.ops) >= memPendingOpCap {
			// Buffer full. Dropping this write silently is the original bug, so
			// give up on memdb entirely instead: mark the warmup abandoned (it
			// will refuse to publish), release the buffer, and shout. Reads then
			// stay on Pebble — slower, but they cannot lie.
			p.memPending.state = memPendingAbandoned
			p.memPending.overflow = true
			buffered := len(p.memPending.ops)
			p.memPending.ops = nil
			p.memPending.mu.Unlock()
			slog.Error("memdb warmup: pending write buffer overflowed, abandoning memdb for this process; reads fall back to Pebble until restart",
				"op", op, "buffered_ops", buffered, "cap", memPendingOpCap)
			return memSyncDeferred
		}
		p.memPending.ops = append(p.memPending.ops, memPendingOp{op: op, fn: fn})
		p.memPending.mu.Unlock()
		return memSyncDeferred
	}
	// Not buffering: either memdb is live (apply now) or it was never published
	// / was abandoned (nothing to do — Pebble is authoritative and every read
	// falls back to it).
	m := p.mem()
	p.memPending.mu.Unlock()
	if m == nil {
		return memSyncSkipped
	}
	if memSyncApplyHook != nil {
		memSyncApplyHook(op)
	}
	applyMemSync(m, op, fn)
	return memSyncApplied
}

// memSyncOutcome is what memSyncWithStore did with a write-through.
type memSyncOutcome int

const (
	// memSyncApplied: run against the published memdb, before the call returned.
	memSyncApplied memSyncOutcome = iota
	// memSyncDeferred: buffered for the warmup replay (or dropped on buffer
	// overflow, which abandons memdb). The closure has not run, or never will.
	memSyncDeferred
	// memSyncSkipped: no memdb to write; Pebble is authoritative.
	memSyncSkipped
)

// memSyncListing is memSyncWithStore for a write to a row the chapter review queue
// lists from. fn reports whether the write changed a field the queue reads
// (listing_fields.go), comparing the row it replaces with the row it writes inside
// the memdb write transaction, where both are in hand. ListingGeneration moves,
// after the write-through has applied, when fn says so.
//
// It also moves when the comparison cannot be made: the write was buffered for the
// warmup replay or dropped because memdb is off (no old row in hand), or fn failed
// (memdb is now known-incomplete). Fail toward freshness: a counter that moves too
// often only costs a rebuild; one that does not move serves a stale queue.
func (p *PebbleStore) memSyncListing(op string, fn func(txn memTxn, m *MemStore) (changed bool, err error)) {
	// Written only by fn, which runs synchronously inside memSyncWithStore when the
	// outcome is memSyncApplied; in the deferred case it runs later on another
	// goroutine and is never read.
	var changed bool
	outcome := p.memSyncWithStore(op, func(txn memTxn, m *MemStore) error {
		c, err := fn(txn, m)
		changed = c || err != nil
		return err
	})
	if outcome != memSyncApplied || changed {
		p.listingGen.Add(1)
	}
}

// memSyncApplyHook runs just before a live memdb write-through applies.
// Test-only; nil in production.
var memSyncApplyHook func(op string)

// applyMemSync runs fn inside a memdb write transaction. Always commits on
// success; aborts and logs on error. Shared by the live path and by the warmup
// replay, so a replayed write behaves exactly like a live one.
func applyMemSync(m *MemStore, op string, fn func(txn memTxn, m *MemStore) error) {
	txn := m.db.Txn(true)
	if err := fn(txn, m); err != nil {
		txn.Abort()
		// The write SUCCEEDED in Pebble and is now absent from memdb: memdb is
		// short by at least one row until the next warmup rebuilds it. Logging
		// that and moving on is what left the unfiltered reference counters
		// answering "referenced by nothing" from a projection they had no
		// reason to trust -- the same divergence warmup row-drops cause, with
		// no warmup involved, so it is recorded through the same mechanism.
		//
		// Attributed to memTableUnknown because fn is an opaque closure and
		// there is genuinely no way to tell which table's insert failed. That
		// taints every table rather than none; see memTableUnknown for why over-
		// refusing is the bounded direction here (PebbleStore falls through to
		// the authoritative scan, so the answer stays correct and only slows).
		m.recordLostRows(memTableUnknown, 1)
		slog.Warn("memdb sync failed (pebble still authoritative); memdb is now known-incomplete until the next warmup",
			"op", op, "error", err)
		return
	}
	txn.Commit()
}

// rowToDelete looks up the row a delete helper is about to remove. It returns
// nil when there is nothing to delete, and also when the lookup itself FAILED:
// that one is not "absent", so it is logged and the table is flagged
// known-incomplete (memdb may keep a row Pebble no longer has). The caller
// carries on rather than returning the error, which would abort the whole
// transaction -- the other deletes in it included -- and taint every table.
func rowToDelete(txn memTxn, m *MemStore, op, table, index string, key any) any {
	obj, err := txn.First(table, index, key)
	if err != nil {
		m.recordLostRows(table, 1)
		logger.ErrorCtx(context.Background(), "memdb sync: could not look up a row to delete, leaving memdb as it is and flagging the table as known-incomplete",
			"op", op, "table", table, "key", key, "error", logger.SanitizeLogErr(err))
		return nil
	}
	return obj
}

// memTxn aliases the memdb transaction type so callers don't have to import
// the memdb package directly.
type memTxn interface {
	Get(table, index string, args ...any) (memdb.ResultIterator, error)
	Insert(table string, obj any) error
	Delete(table string, obj any) error
	DeleteAll(table, index string, args ...any) (int, error)
	First(table, index string, args ...any) (any, error)
}

// ── Book ────────────────────────────────────────────────────────────────────

// UpsertBookToMemDB inserts or replaces a book and its associated relationships
// (book_authors flattened to rows, book_files reloaded from Pebble) in memdb.
//
// DATA-RACE RULE (applies to every Upsert* helper in this file): copy the
// caller's struct BEFORE handing a closure to memSync. During the async warmup
// window the closure is not run inline — it is buffered by memSync and replayed
// much later on the warmup goroutine (publishWarmMemStore → applyMemSync), so a
// closure that captures the caller's pointer dereferences the caller's LIVE
// struct while the caller may still be mutating it (UpdateBook writes book.ID
// after this returns, for example). Caught by -race on CI; see the 2026-08-07
// memdb-warmup-caller-pointer-race todo for the full report.
func (p *PebbleStore) UpsertBookToMemDB(ctx context.Context, book *Book) {
	if book == nil {
		return
	}
	// Snapshot NOW — the closure may run much later, on another goroutine.
	snapshot := *book
	// Deferred: the change is announced after memSync has applied (or
	// buffered) the write-through, so a reader re-evaluating on the
	// announcement cannot read the old memdb row and be stamped current.
	defer p.notifyBooksChanged(snapshot.ID)

	// Fetch the relationship rows BEFORE entering memSync (C816). The closure
	// runs inside go-memdb's single global writer mutex (Txn(true) takes
	// db.writer.Lock()), and these three reads — two point lookups plus a
	// full book-file prefix scan that unmarshals every fingerprint-bearing
	// row — used to run inside it. Every other writer in the process
	// serialized behind that I/O, which is why worker pools on book-level
	// ops bought far less than NumCPU×. Enqueue-time capture is the same
	// contract as the struct snapshot above: any later change to these rows
	// emits its own sync op, so replay order keeps last-write-wins intact.
	bas, baErr := p.GetBookAuthors(snapshot.ID)
	bns, bnErr := p.GetBookNarrators(snapshot.ID)
	files, badFiles, fileErr := p.loadBookFilesForBookID(snapshot.ID)

	// A read that FAILED must not be replayed as "this book has no rows".
	//
	// Each block below clears the book's rows and reinserts what Pebble returned.
	// When the read errored, `bas`/`bns`/`files` are nil -- so clearing and then
	// skipping the reinsert commits an EMPTY set for that book. That is a
	// committed transaction, not an aborted one, so applyMemSync's recordLostRows
	// never fires and the memdb reports itself complete while short.
	//
	// For book_authors that is the fail-OPEN this file's guard exists to close,
	// and it is strictly WORSE than the Pebble path: GetBookAuthors returns an
	// error on an undecodable credit list, and on that identical row the Pebble
	// ref scan (author_bookref.go) is deliberately FATAL. A co-author credited
	// only on this book would count zero and purge-empty-authors would delete a
	// name that exists nowhere else.
	//
	// So: skip the clear entirely, and flag the table. Keeping memdb's existing
	// rows is not provably correct either -- they may be stale-short if the write
	// being synced ADDED a credit -- which is exactly why the flag is required
	// rather than optional. The flag makes the ref counter fall through to the
	// authoritative Pebble scan; the retained rows just avoid making it worse in
	// the meantime.
	p.memSyncListing("UpsertBook", func(txn memTxn, m *MemStore) (bool, error) {
		// What the queue lists: the book row's listed fields and its file set
		// (listing_fields.go), compared against what memdb holds before it is replaced.
		var old *Book
		if obj, err := txn.First(memTableBooks, memIdxID, snapshot.ID); err == nil && obj != nil {
			old, _ = obj.(*Book)
		}
		changed := bookListingChanged(old, &snapshot)

		// Strip heavy fields (Description, BookSigV1, etc.) — memdb
		// only needs lightweight projections for indexed iteration.
		// Pebble retains the full Book; callers needing full payload
		// hit GetBookByID. See memdb_strip.go.
		if err := txn.Insert(memTableBooks, stripBookForMemdb(&snapshot)); err != nil {
			return true, fmt.Errorf("insert book: %w", err)
		}

		// book_authors: clear existing rows for this book, then reinsert from Pebble.
		if baErr != nil {
			m.recordLostRows(memTableBookAuthors, 1)
			slog.Error("memdb sync: could not reload book_authors, leaving memdb rows in place and flagging the table as known-incomplete",
				"book_id", snapshot.ID, "error", baErr)
		} else {
			if _, err := txn.DeleteAll(memTableBookAuthors, memIdxBookID, snapshot.ID); err != nil {
				return true, fmt.Errorf("clear book_authors: %w", err)
			}
			for i := range bas {
				ba := bas[i]
				if err := txn.Insert(memTableBookAuthors, &ba); err != nil {
					return true, fmt.Errorf("insert book_author: %w", err)
				}
			}
		}

		// book_narrators — same shape as book_authors above.
		if bnErr != nil {
			m.recordLostRows(memTableBookNarrators, 1)
			slog.Error("memdb sync: could not reload book_narrators, leaving memdb rows in place and flagging the table as known-incomplete",
				"book_id", snapshot.ID, "error", bnErr)
		} else {
			if _, err := txn.DeleteAll(memTableBookNarrators, memIdxBookID, snapshot.ID); err != nil {
				return true, fmt.Errorf("clear book_narrators: %w", err)
			}
			for i := range bns {
				bn := bns[i]
				if err := txn.Insert(memTableBookNarrators, &bn); err != nil {
					return true, fmt.Errorf("insert book_narrator: %w", err)
				}
			}
		}

		// book_files: clear and reload from Pebble. Flagging matters here too --
		// purge-empty-authors' require_zero_files safety reads a file count.
		if fileErr != nil {
			changed = true // the memdb rows are left as they were, and may be wrong
			m.recordLostRows(memTableBookFiles, 1)
			slog.Error("memdb sync: could not reload book_files, leaving memdb rows in place and flagging the table as known-incomplete",
				"book_id", snapshot.ID, "error", fileErr)
		} else {
			if badFiles > 0 {
				// Some stored rows would not decode, so `files` is short. Keep
				// memdb's rows (deletes have their own sync ops) and only write
				// over them with what did decode.
				changed = true
				m.recordLostRows(memTableBookFiles, badFiles)
			} else {
				if fc, err := bookFilesListingChanged(txn, snapshot.ID, files); err != nil || fc {
					changed = true
				}
				if _, err := txn.DeleteAll(memTableBookFiles, memIdxBookID, snapshot.ID); err != nil {
					return true, fmt.Errorf("clear book_files: %w", err)
				}
			}
			for i := range files {
				bf := files[i]
				if err := txn.Insert(memTableBookFiles, stripBookFileForMemdb(&bf)); err != nil {
					return true, fmt.Errorf("insert book_file: %w", err)
				}
			}
		}
		return changed, nil
	})
}

// DeleteBookFromMemDB removes a book and all of its associated rows.
func (p *PebbleStore) DeleteBookFromMemDB(ctx context.Context, bookID string) {
	if bookID == "" {
		return
	}
	// Deferred: the change is announced after memSync has applied (or
	// buffered) the write-through, so a reader re-evaluating on the
	// announcement cannot read the old memdb row and be stamped current.
	defer p.notifyBooksChanged(bookID)
	// A book delete always moves the listing generation (listing_fields.go).
	p.memSyncListing("DeleteBook", func(txn memTxn, m *MemStore) (bool, error) {
		// Look up existing book object so we can call Delete with the same struct.
		if obj := rowToDelete(txn, m, "DeleteBook", memTableBooks, memIdxID, bookID); obj != nil {
			if err := txn.Delete(memTableBooks, obj); err != nil {
				return true, fmt.Errorf("delete book: %w", err)
			}
		}
		if _, err := txn.DeleteAll(memTableBookAuthors, memIdxBookID, bookID); err != nil {
			return true, fmt.Errorf("delete book_authors: %w", err)
		}
		if _, err := txn.DeleteAll(memTableBookNarrators, memIdxBookID, bookID); err != nil {
			return true, fmt.Errorf("delete book_narrators: %w", err)
		}
		if _, err := txn.DeleteAll(memTableBookFiles, memIdxBookID, bookID); err != nil {
			return true, fmt.Errorf("delete book_files: %w", err)
		}
		return true, nil
	})
}

// ── BookFile ───────────────────────────────────────────────────────────────

func (p *PebbleStore) UpsertBookFileToMemDB(bf *BookFile) {
	if bf == nil {
		return
	}
	snapshot := *bf // copy at enqueue — see the data-race rule on UpsertBookToMemDB
	// Scan-cache stamps, fingerprints and hash writes arrive here once per scanned
	// file and change none of the listed fields: they must not move the listing
	// generation (listing_fields.go).
	p.memSyncListing("UpsertBookFile", func(txn memTxn, _ *MemStore) (bool, error) {
		var old *BookFileCore
		if obj, err := txn.First(memTableBookFiles, memIdxID, snapshot.ID); err == nil && obj != nil {
			old, _ = obj.(*BookFileCore)
		}
		row := snapshot.Core()
		changed := bookFileListingChanged(old, &snapshot)
		return changed, txn.Insert(memTableBookFiles, &row)
	})
}

func (p *PebbleStore) DeleteBookFileFromMemDB(fileID string) {
	if fileID == "" {
		return
	}
	// A file delete always moves the listing generation (listing_fields.go).
	p.memSyncListing("DeleteBookFile", func(txn memTxn, m *MemStore) (bool, error) {
		if obj := rowToDelete(txn, m, "DeleteBookFile", memTableBookFiles, memIdxID, fileID); obj != nil {
			return true, txn.Delete(memTableBookFiles, obj)
		}
		return true, nil
	})
}

// DeleteBookFilesFromMemDB removes many book_file rows in ONE memdb write
// transaction.
//
// WHY this exists rather than looping DeleteBookFileFromMemDB: go-memdb serialises
// every writer behind a single global mutex, so N calls means N acquisitions of a
// lock that every other writer in the process is also queuing on. Deleting 15 rows
// for one book took 15 turns through that mutex; it now takes one. The saving is
// not the txn bookkeeping, it is the contention removed from unrelated writers.
//
// Semantics are otherwise identical to N successive DeleteBookFileFromMemDB calls:
// IDs that are absent from memdb are skipped silently (Pebble stays authoritative,
// and memdb is a derived cache that a later resync will correct anyway). A lookup
// that FAILS is logged and flagged (rowToDelete).
func (p *PebbleStore) DeleteBookFilesFromMemDB(fileIDs []string) {
	if len(fileIDs) == 0 {
		return
	}
	// A file delete always moves the listing generation (listing_fields.go).
	p.memSyncListing("DeleteBookFiles", func(txn memTxn, m *MemStore) (bool, error) {
		for _, id := range fileIDs {
			if id == "" {
				continue
			}
			obj := rowToDelete(txn, m, "DeleteBookFiles", memTableBookFiles, memIdxID, id)
			if obj == nil {
				// Not present, or unreadable (rowToDelete recorded that).
				// memSync aborts the WHOLE txn on a returned error, so one such
				// row must not be one: that would drop the other N-1 deletes.
				continue
			}
			if err := txn.Delete(memTableBookFiles, obj); err != nil {
				return true, fmt.Errorf("delete book_file %s: %w", id, err)
			}
		}
		return true, nil
	})
}

// ── Author ─────────────────────────────────────────────────────────────────

func (p *PebbleStore) UpsertAuthorToMemDB(a *Author) {
	if a == nil {
		return
	}
	snapshot := *a // copy at enqueue — see the data-race rule on UpsertBookToMemDB
	// Only the name is listed (listing_fields.go): an author row written for any
	// other reason does not move the listing generation.
	p.memSyncListing("UpsertAuthor", func(txn memTxn, _ *MemStore) (bool, error) {
		var old *Author
		if obj, err := txn.First(memTableAuthors, memIdxID, snapshot.ID); err == nil && obj != nil {
			old, _ = obj.(*Author)
		}
		changed := authorListingChanged(old, &snapshot)
		return changed, txn.Insert(memTableAuthors, &snapshot)
	})
}

func (p *PebbleStore) DeleteAuthorFromMemDB(id int) {
	// An author delete always moves the listing generation: the name beside every
	// book that named it goes with it (listing_fields.go).
	p.memSyncListing("DeleteAuthor", func(txn memTxn, m *MemStore) (bool, error) {
		if obj := rowToDelete(txn, m, "DeleteAuthor", memTableAuthors, memIdxID, id); obj != nil {
			return true, txn.Delete(memTableAuthors, obj)
		}
		return true, nil
	})
}

// ── Series ─────────────────────────────────────────────────────────────────

func (p *PebbleStore) UpsertSeriesToMemDB(s *Series) {
	if s == nil {
		return
	}
	snapshot := *s // copy at enqueue — see the data-race rule on UpsertBookToMemDB
	p.memSync("UpsertSeries", func(txn memTxn) error {
		return txn.Insert(memTableSeries, &snapshot)
	})
}

func (p *PebbleStore) DeleteSeriesFromMemDB(id int) {
	p.memSyncWithStore("DeleteSeries", func(txn memTxn, m *MemStore) error {
		if obj := rowToDelete(txn, m, "DeleteSeries", memTableSeries, memIdxID, id); obj != nil {
			return txn.Delete(memTableSeries, obj)
		}
		return nil
	})
}

// ── Narrator ───────────────────────────────────────────────────────────────

func (p *PebbleStore) UpsertNarratorToMemDB(n *Narrator) {
	if n == nil {
		return
	}
	snapshot := *n // copy at enqueue — see the data-race rule on UpsertBookToMemDB
	p.memSync("UpsertNarrator", func(txn memTxn) error {
		return txn.Insert(memTableNarrators, &snapshot)
	})
}

func (p *PebbleStore) DeleteNarratorFromMemDB(id int) {
	p.memSyncWithStore("DeleteNarrator", func(txn memTxn, m *MemStore) error {
		if obj := rowToDelete(txn, m, "DeleteNarrator", memTableNarrators, memIdxID, id); obj != nil {
			return txn.Delete(memTableNarrators, obj)
		}
		return nil
	})
}

// ── BookAuthor / BookNarrator (relationships) ──────────────────────────────

func (p *PebbleStore) ReplaceBookAuthorsInMemDB(bookID string, authors []BookAuthor) {
	if bookID == "" {
		return
	}
	// Deferred: the change is announced after memSync has applied (or
	// buffered) the write-through, so a reader re-evaluating on the
	// announcement cannot read the old memdb row and be stamped current.
	defer p.notifyBookCreditsChanged(bookID)
	// Copy the slice at enqueue — the closure iterates it much later during
	// warmup replay, and the caller may reuse/mutate the backing array.
	authors = append([]BookAuthor(nil), authors...)
	// Backfill BookID on every row.
	//
	// memdb's book_authors primary index is a NON-AllowMissing compound index on
	// {BookID, AuthorID} (memdb_schema.go), so a row with an empty BookID makes
	// go-memdb return "object missing primary index", which aborts the whole
	// transaction below -- and SetBookAuthors, having already written the rows
	// to Pebble, still returns nil. Pebble then holds credits that memdb holds
	// none of, and BOTH the filtered author counter and the unfiltered ref
	// guard report 0 for those authors, so a purge deletes them while the book
	// keeps author_ids that no longer resolve. A restart does not repair it:
	// warmup hits the same index rule.
	//
	// One of the 13 non-test SetBookAuthors call sites omitted BookID (the
	// author-split op in handlers/operations). That call site is fixed too, but
	// fixing it alone leaves the trap armed for the next caller: the bookID is
	// right here in the argument list, so there is no reason for a row to reach
	// the index without it.
	//
	// Since 2026-09-12 this OVERRIDES rather than fills: SetBookAuthors stamps
	// Pebble with bookID too, so a row carrying another book's ID would
	// otherwise be indexed in memdb under a book that Pebble never filed it
	// under -- the same divergence, pointed the other way.
	stampBookAuthorsInPlace(bookID, authors)
	p.memSync("ReplaceBookAuthors", func(txn memTxn) error {
		if _, err := txn.DeleteAll(memTableBookAuthors, memIdxBookID, bookID); err != nil {
			return err
		}
		for i := range authors {
			a := authors[i]
			if err := txn.Insert(memTableBookAuthors, &a); err != nil {
				return err
			}
		}
		return nil
	})
}

func (p *PebbleStore) ReplaceBookNarratorsInMemDB(bookID string, narrators []BookNarrator) {
	if bookID == "" {
		return
	}
	// Deferred: the change is announced after memSync has applied (or
	// buffered) the write-through, so a reader re-evaluating on the
	// announcement cannot read the old memdb row and be stamped current.
	defer p.notifyBookCreditsChanged(bookID)
	// Copy the slice at enqueue — see ReplaceBookAuthorsInMemDB.
	narrators = append([]BookNarrator(nil), narrators...)
	// Same primary-index rule as book_authors: {BookID, NarratorID}, not
	// AllowMissing. See ReplaceBookAuthorsInMemDB and junction_bookid.go.
	stampBookNarratorsInPlace(bookID, narrators)
	p.memSync("ReplaceBookNarrators", func(txn memTxn) error {
		if _, err := txn.DeleteAll(memTableBookNarrators, memIdxBookID, bookID); err != nil {
			return err
		}
		for i := range narrators {
			n := narrators[i]
			if err := txn.Insert(memTableBookNarrators, &n); err != nil {
				return err
			}
		}
		return nil
	})
}

// ── AuthorAlias ────────────────────────────────────────────────────────────

func (p *PebbleStore) UpsertAuthorAliasToMemDB(aa *AuthorAlias) {
	if aa == nil {
		return
	}
	snapshot := *aa // copy at enqueue — see the data-race rule on UpsertBookToMemDB
	p.memSync("UpsertAuthorAlias", func(txn memTxn) error {
		return txn.Insert(memTableAuthorAliases, &snapshot)
	})
}

func (p *PebbleStore) DeleteAuthorAliasFromMemDB(id int) {
	p.memSyncWithStore("DeleteAuthorAlias", func(txn memTxn, m *MemStore) error {
		if obj := rowToDelete(txn, m, "DeleteAuthorAlias", memTableAuthorAliases, memIdxID, id); obj != nil {
			return txn.Delete(memTableAuthorAliases, obj)
		}
		return nil
	})
}

func (p *PebbleStore) DeleteAuthorAliasesByAuthorIDFromMemDB(authorID int) {
	p.memSync("DeleteAuthorAliasesByAuthor", func(txn memTxn) error {
		_, err := txn.DeleteAll(memTableAuthorAliases, memIdxAuthorID, authorID)
		return err
	})
}

// ── BlockedHash ────────────────────────────────────────────────────────────

func (p *PebbleStore) UpsertBlockedHashToMemDB(b *DoNotImport) {
	if b == nil {
		return
	}
	snapshot := *b // copy at enqueue — see the data-race rule on UpsertBookToMemDB
	p.memSync("UpsertBlockedHash", func(txn memTxn) error {
		return txn.Insert(memTableBlockedHashes, &snapshot)
	})
}

func (p *PebbleStore) DeleteBlockedHashFromMemDB(hash string) {
	if hash == "" {
		return
	}
	p.memSyncWithStore("DeleteBlockedHash", func(txn memTxn, m *MemStore) error {
		if obj := rowToDelete(txn, m, "DeleteBlockedHash", memTableBlockedHashes, memIdxHash, hash); obj != nil {
			return txn.Delete(memTableBlockedHashes, obj)
		}
		return nil
	})
}

// ── Work ───────────────────────────────────────────────────────────────────
//
// Works are NOT mirrored into memdb (dropped in PR for I2 — 211K rows × ~590B
// = ~120MB heap saved). The write-through helpers are kept as no-op stubs so
// existing call sites compile without churn; Pebble remains source of truth.

func (p *PebbleStore) UpsertWorkToMemDB(w *Work) {}

func (p *PebbleStore) DeleteWorkFromMemDB(id string) {}

// ── Internal helpers ───────────────────────────────────────────────────────

// loadBookFilesForBookID returns every BookFile stored under
// book_file:<bookID>:<fileID>. Used by UpsertBookToMemDB to refresh the
// book_files rows after a book mutation. A row that will not decode is logged and
// counted in undecodable rather than returned as an error, so the rest still load.
func (p *PebbleStore) loadBookFilesForBookID(bookID string) (out []BookFile, undecodable int, err error) {
	prefix := []byte(fmt.Sprintf("book_file:%s:", bookID))
	upper := append([]byte(nil), prefix...)
	upper[len(upper)-1] = ';'
	if err := forEachKeyInRange(p.db, prefix, upper, func(key, value []byte) error {
		if !strings.HasPrefix(string(key), string(prefix)) {
			return nil
		}
		var bf BookFile
		if err := unmarshalBookFile(value, &bf); err != nil {
			undecodable++
			logger.ErrorCtx(context.Background(), "memdb sync: a book_file row will not decode; memdb does not have its current value",
				"book_id", bookID, "key", string(key), "error", logger.SanitizeLogErr(err))
			return nil
		}
		out = append(out, bf)
		return nil
	}); err != nil {
		return nil, 0, err
	}
	return out, undecodable, nil
}
