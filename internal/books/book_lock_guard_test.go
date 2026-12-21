// file: internal/books/book_lock_guard_test.go
// guid: 828ac4e4-73dd-415b-b906-385499ab5edb

package books

import (
	"slices"
	"testing"

	"github.com/falkcorp/mediacore/tasks"
)

// Owner rule (2026-12-21): every job runs beside every other job, the library
// scan included, as long as they touch different books. A kind that declares a
// whole-kind write to books/books WITHOUT PerItem(books) blocks every scan batch
// (and is blocked by them) for its whole run, whatever books it actually
// touches. This guard keeps that list from growing: a new kind that writes
// books/books declares PerItem(books) and locks each book it writes with
// internal/booklock, or it gets a row below with the reason it cannot.
//
// The table may only shrink. A row whose kind now declares PerItem(books), no
// longer writes books/books, or is gone fails too: delete the row.
const (
	// reasonScan: the scan batch itself; its Subjects hold the batch's books.
	reasonScan = "scan batch: narrows to its books with Subjects"
	// reasonSubjects: the kind narrows each run's dispatch write set with
	// Subjects. Converting it to PerItem(books) is still the goal.
	reasonSubjects = "narrows by Subjects; not yet per-item"
	// reasonNotConverted: written before the rule, still to be converted
	// (docs/agent-tasks/every-job-beside-scan/).
	reasonNotConverted        = "not yet converted to per-book locks"
	reasonUnlinkedEntityPurge = "deletes only entities no book links (re-checked per row, scan parked by stand-down lease); no book to hold"
	reasonDeadPrefixSweep     = "deletes dead book-prefix keys once and old operations; writes no live book row"
	reasonWholeIndexPass      = "whole-keyspace index pass: writes index keys, not book rows; no per-book unit"
	// reasonRevertJournal: a revert rewrites whatever its operation
	// journaled, across 48 change types, some keyed by series or author
	// rather than book and some restoring books (merges, deletes) that no
	// longer exist; its book set is not known before the revert reads it.
	// It declares every books resource and runs beside no other writer.
	reasonRevertJournal = "revert's book set is the journal's, not known up front; runs alone"
	// reasonScannerImport: the run is a library scan of one folder
	// (scanner.PerformScan). Its books are found and created as the walk
	// goes, and the scanner locks each one with the scan lock alone, so it
	// can declare PerItem(books) only once the scanner's own locks are
	// internal/booklock holds.
	reasonScannerImport = "runs the folder scanner, which locks books with the scan lock only"
	// reasonWholeLibraryFingerprintWipe: acoustid.reset-all clears every
	// file's fingerprint in one batched store pass
	// (ClearAllAcoustIDFingerprints, which detects and leaves rows that kept
	// changing) and drops the acoustid candidates; there is no per-book unit
	// to hold. Its per-row fallback, for stores without the batch, does hold
	// each row's book, but the batched pass writes every book unheld, so the
	// kind cannot promise PerItem(books).
	reasonWholeLibraryFingerprintWipe = "one batched whole-library fingerprint wipe; no per-book unit"
)

// kindWideBookWriters is every registered kind that writes books/books
// kind-wide without PerItem(books), with why.
var kindWideBookWriters = map[tasks.Kind]string{
	"books.acoustid.reset-all":                     reasonWholeLibraryFingerprintWipe,
	"books.library.folder-auto-scan":               reasonSubjects,
	"books.library.import":                         reasonScannerImport,
	"books.library.scan-process":                   reasonScan,
	"books.maintenance.book-atpath-index-backfill": reasonWholeIndexPass,
	"books.maintenance.book-hash-index-repair":     reasonWholeIndexPass,
	"books.maintenance.ident-index-rebuild":        reasonWholeIndexPass,
	"books.maintenance.purge-empty-authors":        reasonUnlinkedEntityPurge,
	"books.maintenance.purge-empty-narrators":      reasonUnlinkedEntityPurge,
	"books.maintenance.retention-and-hygiene":      reasonDeadPrefixSweep,
	"books.operations.revert":                      reasonRevertJournal,
}

func TestBookLockGuard_KindWideBookWritersAreListed(t *testing.T) {
	books := tasks.Res("books", "books")
	kinds := registeredBooksKinds(t)
	for k, d := range kinds {
		e := tasks.CommonOf(d).Effects
		if !slices.Contains(e.WriteSet(), books) || slices.Contains(e.PerItemSet(), books) {
			continue
		}
		if _, ok := kindWideBookWriters[k]; !ok {
			t.Errorf("%s writes books/books kind-wide, so every scan batch waits for it and it waits for every batch. "+
				"Declare Effects.PerItem(books) and lock each book it writes with internal/booklock "+
				"(Hold before reading the book, release after writing it), or add a kindWideBookWriters row saying why it cannot", k)
		}
	}
	for k := range kindWideBookWriters {
		d, ok := kinds[k]
		if !ok {
			t.Errorf("kindWideBookWriters lists %s, which is not a registered books kind: delete the row", k)
			continue
		}
		e := tasks.CommonOf(d).Effects
		if !slices.Contains(e.WriteSet(), books) || slices.Contains(e.PerItemSet(), books) {
			t.Errorf("%s no longer writes books/books kind-wide: delete its kindWideBookWriters row", k)
		}
	}
}
