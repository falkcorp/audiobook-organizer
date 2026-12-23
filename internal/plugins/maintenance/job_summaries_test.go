// file: internal/plugins/maintenance/job_summaries_test.go
// guid: 4595852f-cdaf-4d38-96b3-828078a3c119

package maintenance

import (
	"encoding/json"
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/maintenance/jobs"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/stretchr/testify/require"
)

type summaryStore struct{ *database.MockStore }

func (summaryStore) IsBookAggregatesBackfillDone() bool    { return false }
func (summaryStore) MarkBookAggregatesBackfillDone() error { return nil }

func TestMaintenanceJobRunSummaries(t *testing.T) {
	libroot.SetForTest(t, "")
	store := summaryStore{&database.MockStore{
		GetAllBooksCoreFunc:     func(int, int) ([]database.BookCore, error) { return []database.BookCore{{ID: "b"}}, nil },
		GetBookByIDFunc:         func(id string) (*database.Book, error) { return &database.Book{ID: id}, nil },
		ListBookIDsFunc:         func() ([]string, error) { return []string{"b"}, nil },
		GetAllBookFilesCoreFunc: func() ([]database.BookFileCore, error) { return []database.BookFileCore{{ID: "f", BookID: "b"}}, nil },
	}}
	defs, err := jobs.Kinds(jobs.KindDeps{NewStore: func(tasks.Writer) jobs.Store { return store }}, nil)
	require.NoError(t, err)
	for _, id := range []string{"backfill-book-files", "recompute-book-aggregates", "backfill-file-hashes"} {
		t.Run(id, func(t *testing.T) {
			kind := tasks.Kind("books.maintenance." + id)
			def := t6g1ByKind(t, defs, kind)
			result, h, err := runT6G1Full(t, def, tasks.ModeLive, nil, "", nil)
			require.NoError(t, err)
			runs := newNativeRuns(t)
			putNativeRun(t, runs, nativeRunAt(h.RunID(), kind, h.Mode(), tasks.StateRunning, time.Now()))
			finishNativeRun(t, runs, h.RunID(), tasks.StateSucceeded, result)
			rec, err := runs.Get(t.Context(), h.RunID())
			require.NoError(t, err)
			if id == "backfill-book-files" {
				require.JSONEq(t, `{"dry_run":false,"books_scanned":1,"candidate_files":0,"created":0,"errors":0}`, string(rec.Result))
				return
			}
			var summary string
			require.NoError(t, json.Unmarshal(rec.Result, &summary))
			if id == "recompute-book-aggregates" {
				require.Equal(t, "Processed 1 books (updated=1, skipped=0, failed=0, dry_run=false)", summary)
			} else {
				require.Contains(t, summary, "skipped_no_path=1")
			}
		})
	}
}

func TestJobSummaryPhrases(t *testing.T) {
	for _, tc := range []struct{ got, want string }{
		{tombstoneCleanupResult{}.RunSummary(), "no chains of deleted records to resolve"},
		{reviewHoldPayloadCheckResult{Scanned: 2}.RunSummary(), "2 review holds checked, every payload readable"},
		{tempFileCleanupResult{Removed: 4}.RunSummary(), "4 temporary files removed"},
		{transcodeTempCleanupResult{Removed: 3, Swept: 4, Paths: 5}.RunSummary(), "3 temporary files removed, 4 of 5 folders checked"},
		{cleanupActivityLogResult{}.RunSummary(), "activity log up to date, nothing to clean up"},
		{cleanupOldBackupsResult{}.RunSummary(), "no old backup files removed"},
		{purgeDeletedRunSummary(), "checked deleted books for permanent removal"},
		{verifyBookPathsRunSummary(2), "2 books checked against the path index"},
		{verifyBookPathsRunSummary(0), "no books to check"},
		{indexBookPathsRunSummary(2), "2 books indexed by path"},
		{bookHashIndexRepairRunSummary(2, 3), "2 hash entries added, 3 removed"},
		{authorBooksLegacyRetireRunSummary(2), "2 old author index entries removed"},
		{bookfileAcoustidIndexRepairRunSummary(2, 3), "2 orphaned audio fingerprints found, 3 removed"},
		{bookfileAcoustidIndexRepairRunSummary(0, 0), "no orphaned audio fingerprints found"},
		{bookShapeReportRunSummary(2), "2 book layout issues found"},
		{bookShapeReportRunSummary(0), "no book layout issues found"},
		{booksigRecoveryAuditRunSummary(2, 3, 4), "2 books checked, 3 fields restored, 4 restore errors"},
		{booksigSidecarMigrateRunSummary(2, 3), "2 signatures migrated, 3 newer copies kept"},
		{chaptersBackfillRunSummary(2, 3), "2 books with chapters saved, 3 cleared"},
		{optimizeRunSummary(2, 3), "2 maintenance jobs succeeded, 3 failed"},
		{orphanBookFilesRunSummary(2), "2 orphaned file records found"},
		{orphanBookFilesRunSummary(0), "no orphaned file records found"},
		{probeDirectoryBooksRunSummary(2, 3, 4), "2 folders checked, 3 linked, 4 still need review"},
		{probeDirectoryBooksRunSummary(0, 0, 0), "no folders to check"},
		{relinkUnlinkedRunSummary(2, 3, 4), "2 of 3 unlinked books repaired, 4 errors"},
		{recoverMissingFilesRunSummary(2, 3, 4), "2 missing files, 3 paths updated, 4 files linked"},
		{recoverMissingFilesRunSummary(0, 0, 0), "no missing files found"},
		{regroupShatteredAiRunSummary(2, 3), "2 groups detected, 3 review holds written"},
		{repairTranscribeStatusRunSummary(2), "2 transcription records repaired"},
		{repairTranscribeStatusRunSummary(0), "no transcription records repaired"},
		{coverOpsRunSummary(2, 3), "2 folder covers applied, 3 errors"},
		{coverTextRunSummary(2, 3), "2 cover images read, 3 failed"},
		{authorSplitRunSummary(2, 3, 4), "2 composite authors split, 3 books updated, 4 errors"},
		{productionAuthorsRunSummary(2, 3), "2 books resolved, 3 lookups failed"},
		{authorConjunctionRepairRunSummary(2, 3), "2 author names repaired, 3 books relinked"},
		{authorDuplicateMergeRunSummary(2, 3), "2 duplicate authors merged, 3 books relinked"},
		{authorPurgeEmptyRunSummary(2, 3), "2 empty authors removed, 3 failed"},
		{authorStripMergeRunSummary(2, 3, 4), "2 authors merged, 3 removed, 4 books affected"},
		{authorTitleFragmentReportRunSummary(2, 3), "2 of 3 author names flagged"},
		{authorTitleFragmentReportRunSummary(0, 0), "no suspicious author names found"},
		{authorWhitespaceCollisionReportRunSummary(2, 3), "2 author names in 3 matching groups"},
		{authorWhitespaceCollisionReportRunSummary(0, 0), "no matching author names found"},
		{autoMatchTranscribedRunSummary(2, 3), "2 matches applied from 3 books checked"},
		{seriesDenumberOpRunSummary(2, 3), "2 books moved into 3 series"},
		{tagBackfillRunSummary(2, 3), "2 tag records written, 3 skipped"},
		{titleBackfillRunSummary(2, 3), "2 titles updated, 3 books skipped"},
		{titleRepairRunSummary(2, 3), "2 titles repaired from 3 books checked"},
	} {
		if tc.got != tc.want {
			t.Errorf("summary = %q, want %q", tc.got, tc.want)
		}
	}
}
