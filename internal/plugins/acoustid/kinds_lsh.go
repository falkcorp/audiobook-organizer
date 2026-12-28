// file: internal/plugins/acoustid/kinds_lsh.go
// guid: 1424c98c-df69-4ed6-b47b-b008743b5cb1

package acoustid

import (
	"encoding/json"
	"time"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
)

// lshBackfillNative is the native acoustid.lsh-backfill kind. HEAD has no
// preview (the op re-saves rows to fire the index hook), so a native Preview is
// refused.
func (p *Plugin) lshBackfillNative(d KindDeps, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	c := kindCommon(lshBackfillKind, sched, false)
	c.Title = "Backfill LSH fingerprint index"
	c.Help = lshBackfillHelp
	// Writes found by reading: the only write is Writer.UpdateBookFile, whose
	// table row (internal/maintenance/resources, "UpdateBookFile") is the book_files
	// row plus the book aggregate it recomputes (books, authors, metadata_cache,
	// indexes). The fpidx/fpidx_meta rows the index hook writes inside that call
	// are fingerprint_index, which the table row does not name; it is declared
	// here on top of the row (seams.d/F5-05.md). HEAD declares no Writes.
	// PerItem(books): each file's save holds its book (booklock) for the
	// re-read and the write; the slow decode or lookup runs unlocked.
	c.Effects = tasks.Writes(res(bookres.Authors, bookres.BookFiles, bookres.Books, bookres.FingerprintIndex, bookres.Indexes, bookres.MetadataCache)...).
		PerItem(res(bookres.Books, bookres.MetadataCache, bookres.Indexes)...)
	// FromZero after a restart (HEAD was Drop): the pass is idempotent, and rows
	// HasLSHIndex already covers are skipped on a re-run.
	c.Resume = tasks.ResumeFromZero
	c.Priority = tasks.PriorityLow
	c.ConcurrencyKey = fingerprintKey
	c.Timeout = 2 * time.Hour
	return tasks.Task(lshBackfillKind, tasks.TaskSpec[json.RawMessage, lshBackfillResult]{
		Common: c,
		Run: func(rc *tasks.RC, raw json.RawMessage) (lshBackfillResult, error) {
			if err := refuseKindModeKeys(lshBackfillKind, raw); err != nil {
				return lshBackfillResult{}, err
			}
			if err := kindLiveOnly(rc, lshBackfillKind); err != nil {
				return lshBackfillResult{}, err
			}
			if err := errNeed(lshBackfillKind, "Store", d.Store != nil); err != nil {
				return lshBackfillResult{}, err
			}
			w, err := writerFor(lshBackfillKind, d, rc)
			if err != nil {
				return lshBackfillResult{}, err
			}
			return lshBackfillCore(rc.Context(), lshBackfillEnv{kindEnv: nativeEnv(rc), Store: d.Store, Writer: w})
		},
	})
}
