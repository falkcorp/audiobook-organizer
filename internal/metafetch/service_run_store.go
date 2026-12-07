// file: internal/metafetch/service_run_store.go
// version: 1.0.0
// guid: 0c5e8b27-4f1a-4d93-a6b8-2e7f9d1c3a54
// last-edited: 2026-12-06

package metafetch

// ForRunStore returns a fetch service over db with this (the process) service's
// wiring, for one native task run (F5-18, TODO-F5-18-GATED-FETCH). db is the
// run's gated store (metafetchgate.Wrap over the run's writer), and the
// returned service must have no other route to the books store: every write it
// makes to the library goes through db, so the run's fence, Preview refusal and
// Effects see it.
//
// Field by field:
//
// Copied (they read, compute, or record a ledger entry about the run, and
// write no library state):
//   - the source chain: shared, not copied (chainFrom), so the Hardcover
//     limiter and the per-source circuit breakers stay process-wide and a
//     settings edit still rebuilds the one chain;
//   - the Open Library dump store source, the catalog matcher, the embedding
//     and LLM candidate scorers;
//   - the test overrides (override sources, the ASIN lookup and local ISBN
//     lookup overrides), so a test's process service and its runs agree;
//   - the outcome ledger and the activity service: the per-book stage ledger
//     and the activity log, which record what the run did and hold no library
//     state (seams.d/F5-18b.md lists the activity log as an accepted unfenced
//     write; the outcome ledger is the same kind of record);
//   - the Deluge protected-path guard and the per-path lock: a refusal and a
//     lock, no write of their own.
//
// Left out (each is a second route to the store, or file work no native kind
// that runs this service declares):
//   - the dedup engine and the op enqueuer: the post-apply duplicate check
//     runs CheckBook on a background goroutine with its own context, writing
//     candidates around the run's gate. A native run's applies are not
//     followed by that check; the next scheduled scan picks the book up;
//   - the ASIN backfill queue: Add clears the book's stored no-match markers
//     through the plugin's callback and later enqueues a HEAD operation, both
//     outside the run. The scheduled metafetch.asin-backfill walk re-checks
//     every book without an ASIN, so a skipped hand-off is picked up there;
//   - the file provenance recorder, the file-work scheduler and the file write
//     gate: file work after an apply (cover embed, rename, tag writes) is not
//     wired for native runs (seams.d/F5-18b.md: it may write user_state and
//     files, which neither consuming kind declares). With no scheduler,
//     auto-fetch downloads the cover only and touches no audio file;
//   - the organize service is not copied: it is built lazily over db, so it
//     too writes through the gate.
func (mfs *Service) ForRunStore(db Store) *Service {
	run := &Service{db: db, chainFrom: mfs}
	if mfs.chainFrom != nil {
		run.chainFrom = mfs.chainFrom
	}
	run.olStoreSource.Store(mfs.olStoreSource.Load())
	run.catalogMatcher.Store(mfs.catalogMatcher.Load())
	run.overrideSources = mfs.overrideSources
	run.asinLookupOverride = mfs.asinLookupOverride
	run.localISBNLookupOverride = mfs.localISBNLookupOverride
	run.activityService = mfs.activityService
	run.outcomes = mfs.outcomes
	run.metadataScorer = mfs.metadataScorer
	run.llmScorer = mfs.llmScorer
	run.safeWriteDeps = mfs.safeWriteDeps
	run.pathLock = mfs.pathLock
	return run
}
