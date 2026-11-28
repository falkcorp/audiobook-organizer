// file: internal/maintenance/jobs/backfill_merge_undo_pointers_result_test.go
// version: 0.1.0
// guid: 0d7e53a9-b2c4-4186-a9f3-6e1c8d02b745
// last-edited: 2026-11-28

package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/maintenance"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
)

// bmupUnreadableStore fails the point read of the named combine journals, the
// way a journal that went bad between the listing and the decision does. The
// listing (ScanPrefix) still sees them, so the job counts each as a failure.
type bmupUnreadableStore struct {
	*database.PebbleStore
	bad map[string]bool
}

func (s *bmupUnreadableStore) GetRaw(key string) ([]byte, error) {
	if id, ok := strings.CutPrefix(key, "merge:combine-journal:"); ok && s.bad[id] {
		return nil, errors.New("journal row unreadable")
	}
	return s.PebbleStore.GetRaw(key)
}

// TestBackfillMergeUndoPointers_ResultCountsAreExactAndFailuresSurviveTheCap:
// a preview over more journals than the Result's per-verdict cap. The counts
// are exact; the Result states the cap and the omission per verdict; the failed
// journals are listed first, ahead of every capped verdict; and the job writes
// no op_result row.
func TestBackfillMergeUndoPointers_ResultCountsAreExactAndFailuresSurviveTheCap(t *testing.T) {
	ps, err := database.NewPebbleStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = ps.Close() })
	store := &bmupUnreadableStore{PebbleStore: ps, bad: map[string]bool{}}

	const wouldWrite, notUndoable, failed = resultItemCap + 20, resultItemCap + 10, resultItemCap + 5
	past := time.Now().Add(-time.Hour).UTC()
	write := func(absorbed bool) string {
		j := merge.NewCombineJournal("book-bruce-wayne")
		j.Status, j.CreatedAt = merge.CombineJournalApplied, past
		if absorbed {
			j.Absorbed = []merge.CombineAbsorbed{{BookID: "book-dick-grayson"}}
		}
		require.NoError(t, merge.WriteCombineJournal(ps, j))
		return j.ID
	}
	for range wouldWrite {
		write(true)
	}
	for range notUndoable {
		write(false) // an emptied journal: a combine refused before its first write
	}
	for range failed {
		store.bad[write(true)] = true
	}

	var saved any
	ctx := maintenance.WithOperationID(context.Background(), "op-backfill-scale")
	ctx = maintenance.WithResultSetter(ctx, func(v any) error { saved = v; return nil })
	runErr := (&backfillMergeUndoPointersJob{}).Run(ctx, store, &bdiReporter{}, true)
	require.Error(t, runErr, "failed journals still fail the run")
	require.NotNil(t, saved, "the Result is saved even when the run fails")
	raw, err := json.Marshal(saved)
	require.NoError(t, err)
	var res backfillPointerResult
	require.NoError(t, json.Unmarshal(raw, &res))

	all := wouldWrite + notUndoable + failed
	require.True(t, res.DryRun)
	require.Equal(t, backfillPointerCounts{Journals: all, WouldWrite: wouldWrite, NotUndoable: notUndoable, Failed: failed}, res.Counts)
	d := res.Detail
	require.Equal(t, 250, d.ItemCapPerStatus, "the Result states the cap")
	require.Equal(t, []string{"failed"}, d.ListedInFull)
	require.Equal(t, wouldWrite, d.Totals[merge.PointerBackfillWouldWrite], "totals are counted, not read off the capped list")
	require.Equal(t, notUndoable, d.Totals[merge.PointerBackfillNotUndoable])
	require.Equal(t, failed, d.Totals["failed"])
	require.Equal(t, wouldWrite-resultItemCap, d.Omitted[merge.PointerBackfillWouldWrite], "omission is stated per verdict")
	require.Equal(t, notUndoable-resultItemCap, d.Omitted[merge.PointerBackfillNotUndoable])
	require.Equal(t, 0, d.Omitted["failed"], "failed journals are never cut, though they outnumber the cap")

	require.Len(t, d.Items, failed+2*resultItemCap)
	for i, it := range d.Items {
		if i < failed {
			require.Contains(t, it.Error, "journal row unreadable", "item %d: a failed journal must come first", i)
			continue
		}
		require.Empty(t, it.Error, "item %d", i)
		require.Contains(t, []string{merge.PointerBackfillWouldWrite, merge.PointerBackfillNotUndoable}, it.Verdict)
	}
	rows, err := ps.GetOperationResults("op-backfill-scale")
	require.NoError(t, err)
	require.Empty(t, rows, "the job wrote op_result rows")
}
