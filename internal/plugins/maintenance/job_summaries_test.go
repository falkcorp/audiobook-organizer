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
