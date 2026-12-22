// file: internal/server/handlers/repairs/ready_test.go
// guid: 153d31db-5c09-41f9-96ba-2867fc5b4664

package repairs

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

// Ready on the list and CountReady for the summary are the same answer, and an
// apply takes the fixer off both until a newer trial completes.
func TestReady_ListAndCountAgree(t *testing.T) {
	r, _, ops := setup(t)
	const id = "version-group-primary-repair"
	reg := repairs.NewRegistry()
	require.NoError(t, reg.Register(stubFixer{id: id, group: repairs.GroupVersions, rank: 1}))
	require.NoError(t, reg.Register(stubFixer{id: "other", group: repairs.GroupDuplicates, rank: 1}))
	h := New(reg, &fakeEnqueuer{}, ops)

	check := func(want bool, why string) {
		t.Helper()
		got := data[struct {
			Fixers []FixerInfo `json:"fixers"`
		}](t, do(r, http.MethodGet, "/api/v1/repairs", ""))
		n := 0
		for _, f := range got.Fixers {
			if f.Ready {
				require.Equal(t, id, f.ID)
				n++
			}
		}
		require.Equal(t, want, n == 1, why)
		c, err := h.CountReady(context.Background())
		require.NoError(t, err)
		require.Equal(t, n, c, why)
	}

	check(false, "no completed trial is recorded")
	ops.settings[repairs.LastCompletedPlanKey(id)] = "op-plan"
	check(true, "a completed trial with rows to apply")

	planned := ops.rows["op-plan"].QueuedAt
	ops.rows["op-apply"] = &database.OperationV2Row{ID: "op-apply", DefID: repairs.ApplyOpID, Status: "completed", QueuedAt: planned.Add(time.Minute)}
	ops.settings[repairs.LastApplyKey(id)] = "op-apply"
	check(false, "applied from")

	ops.addPlan(t, "op-plan-2", id, planned.Add(2*time.Minute), planRows(8))
	ops.settings[repairs.LastPlanKey(id)] = "op-plan-2"
	ops.settings[repairs.LastCompletedPlanKey(id)] = "op-plan-2"
	check(true, "a newer trial found more")
}

// A trial whose rows could not be read in time is asked about again, not
// remembered as having nothing to apply.
func TestCountReady_DoesNotRememberAFailedRead(t *testing.T) {
	_, h, core, _, _ := setupCore(t)
	core.rowsErr = context.DeadlineExceeded
	_, err := h.CountReady(context.Background())
	require.NoError(t, err)
	core.rowsErr = nil
	n, err := h.CountReady(context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, n)
}

func TestCountReady_ADeadlineIsAnErrorNotAShorterCount(t *testing.T) {
	_, h, _, _, _ := setupCore(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := h.CountReady(ctx)
	require.ErrorIs(t, err, context.Canceled)
}
