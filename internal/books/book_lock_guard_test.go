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
	reasonNotConverted = "not yet converted to per-book locks"
)

// kindWideBookWriters is every registered kind that writes books/books
// kind-wide without PerItem(books), with why.
var kindWideBookWriters = map[tasks.Kind]string{
	"books.acoustid.backfill":                                  reasonNotConverted,
	"books.acoustid.fingerprint-duration-repair":               reasonNotConverted,
	"books.acoustid.fingerprint-rescan":                        reasonNotConverted,
	"books.acoustid.lookup-online":                             reasonNotConverted,
	"books.acoustid.lsh-backfill":                              reasonNotConverted,
	"books.acoustid.reset-all":                                 reasonNotConverted,
	"books.ai.author-merge-apply":                              reasonNotConverted,
	"books.ai.author-scan-apply":                               reasonNotConverted,
	"books.dedup.auto-resolve":                                 reasonNotConverted,
	"books.dedup.book-combine":                                 reasonNotConverted,
	"books.dedup.book-merge":                                   reasonNotConverted,
	"books.dedup.build-isbn-index":                             reasonNotConverted,
	"books.dedup.check-book":                                   reasonNotConverted,
	"books.dedup.full-scan":                                    reasonNotConverted,
	"books.dedup.quarantine-chapter-artifacts":                 reasonNotConverted,
	"books.dedup.series-dedup":                                 reasonNotConverted,
	"books.dedup.split-book-bulk-merge":                        reasonNotConverted,
	"books.deluge.centralize":                                  reasonNotConverted,
	"books.deluge.link-backfill":                               reasonNotConverted,
	"books.entities.author-merge":                              reasonNotConverted,
	"books.entities.author-reclassify":                         reasonNotConverted,
	"books.entities.resolve-production-author":                 reasonNotConverted,
	"books.itunes.clone-into-library":                          reasonNotConverted,
	"books.library.ai-parse":                                   reasonNotConverted,
	"books.library.bulk-write-back":                            reasonNotConverted,
	"books.library.folder-auto-scan":                           reasonSubjects,
	"books.library.import":                                     reasonNotConverted,
	"books.library.organize":                                   reasonNotConverted,
	"books.library.organize-when-scanned":                      reasonNotConverted,
	"books.library.purge-soft-deleted":                         reasonNotConverted,
	"books.library.scan-process":                               reasonScan,
	"books.library.transcode":                                  reasonNotConverted,
	"books.library.write-back-pending":                         reasonNotConverted,
	"books.maintenance.author-conjunction-repair":              reasonNotConverted,
	"books.maintenance.author-duplicate-merge":                 reasonNotConverted,
	"books.maintenance.author-id-repair":                       reasonNotConverted,
	"books.maintenance.author-path-link":                       reasonNotConverted,
	"books.maintenance.author-split-scan":                      reasonNotConverted,
	"books.maintenance.author-strip-merge":                     reasonNotConverted,
	"books.maintenance.auto-match-transcribed":                 reasonNotConverted,
	"books.maintenance.backfill-book-files":                    reasonNotConverted,
	"books.maintenance.backfill-file-hashes":                   reasonNotConverted,
	"books.maintenance.backfill-metadata-source-hash":          reasonNotConverted,
	"books.maintenance.book-atpath-index-backfill":             reasonNotConverted,
	"books.maintenance.book-hash-index-repair":                 reasonNotConverted,
	"books.maintenance.booksig-recovery-audit":                 reasonNotConverted,
	"books.maintenance.booksig-sidecar-migrate":                reasonNotConverted,
	"books.maintenance.build-folder-book-files":                reasonNotConverted,
	"books.maintenance.bulk-deluge-import":                     reasonNotConverted,
	"books.maintenance.bulk-write-back":                        reasonNotConverted,
	"books.maintenance.chapters-backfill":                      reasonNotConverted,
	"books.maintenance.cleanup-series":                         reasonNotConverted,
	"books.maintenance.dedup-books":                            reasonNotConverted,
	"books.maintenance.dedupe-book-file-rows":                  reasonNotConverted,
	"books.maintenance.duration-backfill":                      reasonNotConverted,
	"books.maintenance.enrich-book-files":                      reasonNotConverted,
	"books.maintenance.extract-wav-clips":                      reasonSubjects,
	"books.maintenance.extract-wav-clips.batch":                reasonSubjects,
	"books.maintenance.fix-author-narrator-swap":               reasonNotConverted,
	"books.maintenance.fix-read-by-narrator":                   reasonNotConverted,
	"books.maintenance.fix-version-groups":                     reasonNotConverted,
	"books.maintenance.folder-cover-backfill":                  reasonNotConverted,
	"books.maintenance.fs-regroup-xml":                         reasonNotConverted,
	"books.maintenance.ident-index-rebuild":                    reasonNotConverted,
	"books.maintenance.intro-migrate-single-file":              reasonSubjects,
	"books.maintenance.intro-migrate-single-file.batch":        reasonSubjects,
	"books.maintenance.malformed-m4b-remux":                    reasonNotConverted,
	"books.maintenance.malformed-m4b-transcode":                reasonNotConverted,
	"books.maintenance.mark-missing-files":                     reasonNotConverted,
	"books.maintenance.merge-chapter-groups":                   reasonNotConverted,
	"books.maintenance.merge-same-path-dupes":                  reasonNotConverted,
	"books.maintenance.missing-file-repoint":                   reasonNotConverted,
	"books.maintenance.move-book-file-rows":                    reasonNotConverted,
	"books.maintenance.movement-atom-cleanup":                  reasonNotConverted,
	"books.maintenance.name-identifiers-backfill":              reasonNotConverted,
	"books.maintenance.normalize-primary-flags":                reasonNotConverted,
	"books.maintenance.probe-directory-books":                  reasonNotConverted,
	"books.maintenance.prune-book-snapshots":                   reasonNotConverted,
	"books.maintenance.purge-deleted":                          reasonNotConverted,
	"books.maintenance.purge-empty-authors":                    reasonNotConverted,
	"books.maintenance.purge-empty-narrators":                  reasonNotConverted,
	"books.maintenance.purge-unknown-author-duplicates":        reasonNotConverted,
	"books.maintenance.recompute-book-aggregates":              reasonNotConverted,
	"books.maintenance.recover-missing-files":                  reasonNotConverted,
	"books.maintenance.refetch-missing-authors":                reasonNotConverted,
	"books.maintenance.relink-missing-to-itunes":               reasonNotConverted,
	"books.maintenance.relink-unlinked-books":                  reasonNotConverted,
	"books.maintenance.repair-library-state":                   reasonNotConverted,
	"books.maintenance.repair-merged-user-state":               reasonNotConverted,
	"books.maintenance.repair-transcribe-status":               reasonNotConverted,
	"books.maintenance.repoint-book-file-rows":                 reasonNotConverted,
	"books.maintenance.repoint-missing-to-folder-audio":        reasonNotConverted,
	"books.maintenance.repoint-unrecorded-renames":             reasonNotConverted,
	"books.maintenance.repoint-version-primary":                reasonNotConverted,
	"books.maintenance.resolve-production-authors":             reasonNotConverted,
	"books.maintenance.retention-and-hygiene":                  reasonNotConverted,
	"books.maintenance.revert-metadata-fetch":                  reasonNotConverted,
	"books.maintenance.rewrite-path-prefix":                    reasonNotConverted,
	"books.maintenance.scan-composer-tags":                     reasonNotConverted,
	"books.maintenance.series-denumber":                        reasonNotConverted,
	"books.maintenance.series-phantom-repair":                  reasonNotConverted,
	"books.maintenance.split-joined-narrators":                 reasonNotConverted,
	"books.maintenance.tag-backfill":                           reasonNotConverted,
	"books.maintenance.title-backfill":                         reasonNotConverted,
	"books.maintenance.title-repair":                           reasonNotConverted,
	"books.maintenance.transcribe-book-intros":                 reasonNotConverted,
	"books.maintenance.transcribe-file-intros":                 reasonSubjects,
	"books.maintenance.transcribe-file-intros.batch":           reasonSubjects,
	"books.maintenance.trash-cleanup":                          reasonNotConverted,
	"books.maintenance.version-group-primary-repair":           reasonNotConverted,
	"books.metadata.apply-when-scanned":                        reasonNotConverted,
	"books.metadata.batch-apply-refusals-reset":                reasonNotConverted,
	"books.metadata.batch-save":                                reasonNotConverted,
	"books.metafetch.asin-backfill":                            reasonSubjects,
	"books.metafetch.asin-backfill-books":                      reasonSubjects,
	"books.metafetch.description-backfill":                     reasonSubjects,
	"books.metafetch.explicit-backfill":                        reasonSubjects,
	"books.metafetch.genre-backfill":                           reasonSubjects,
	"books.operations.revert":                                  reasonNotConverted,
	"books.reconcile.apply":                                    reasonNotConverted,
	"books.repairs.consolidation-leftovers":                    reasonNotConverted,
	"books.repairs.dedup.series-prune":                         reasonNotConverted,
	"books.repairs.duplicate-copies":                           reasonNotConverted,
	"books.repairs.folder-books":                               reasonNotConverted,
	"books.repairs.fragment-consolidation":                     reasonNotConverted,
	"books.repairs.maintenance.added-at-from-source":           reasonNotConverted,
	"books.repairs.maintenance.audible-read-status":            reasonNotConverted,
	"books.repairs.maintenance.author-named-series":            reasonNotConverted,
	"books.repairs.maintenance.auto-filled-status":             reasonNotConverted,
	"books.repairs.maintenance.import-library-state":           reasonNotConverted,
	"books.repairs.maintenance.merge-cleanup":                  reasonNotConverted,
	"books.repairs.maintenance.partial-download-copies":        reasonNotConverted,
	"books.repairs.maintenance.refetch-lost-candidates":        reasonNotConverted,
	"books.repairs.maintenance.relink-pre-fix-imports":         reasonNotConverted,
	"books.repairs.maintenance.repair-combined-author-credits": reasonNotConverted,
	"books.repairs.maintenance.repair-junk-authors":            reasonNotConverted,
	"books.repairs.maintenance.repair-junk-titles":             reasonNotConverted,
	"books.repairs.maintenance.repair-swapped-title-author":    reasonNotConverted,
	"books.repairs.maintenance.reparse-folder-names":           reasonNotConverted,
	"books.repairs.maintenance.scan-title-revert":              reasonNotConverted,
	"books.repairs.maintenance.tag-franchise":                  reasonNotConverted,
	"books.repairs.maintenance.version-twin-metadata":          reasonNotConverted,
	"books.repairs.master-list-import":                         reasonNotConverted,
	"books.repairs.reconcile.missing-files":                    reasonNotConverted,
	"books.repairs.retired-versions":                           reasonNotConverted,
	"books.repairs.version-group-primary-repair":               reasonNotConverted,
	"books.scheduler.metadata-upgrade":                         reasonNotConverted,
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
