// file: internal/server/maintenance_result_bridge_test.go
// guid: 412f096a-5425-4739-b76e-41cc5089d2d4

package server

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart/taskstarttest"
	"github.com/falkcorp/mediacore/tasks"
)

// A real bulk chapter merge needs an explicit "dry_run": false. An empty body,
// {}, or an explicit null must all resolve to the advertised dry-run default,
// and that resolved value is the mode of the run it starts.
func TestRunMaintenanceJob_MergeChapterGroupsWithoutExplicitFalseIsADryRun(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()
	client := &taskstarttest.Client{}
	server.taskClient = client.Provider()

	for _, body := range []string{"", `{}`, `{"dry_run": null}`, `{"min_files": 3}`} {
		w := postMaintenanceJob(t, server, "merge-chapter-groups", body)
		if w.Code != http.StatusAccepted {
			t.Fatalf("body %q: status = %d, want 202; %s", body, w.Code, w.Body.String())
		}
		starts := client.Starts()
		if got := starts[len(starts)-1].Req.Mode; got != tasks.ModeRequestPreview {
			t.Fatalf("body %q started a REAL merge (mode %v)", body, got)
		}
	}
}

// Every path into the op -- not only the HTTP dispatcher -- must read empty
// params, or params without dry_run, as the job's ADVERTISED default. A
// requeue/resume enqueues with nil params, and the Run closure used to decode
// that to DryRun=false: a real mutation for a dry-run-default job.
func TestMaintenanceOpRun_EmptyParamsHonourAdvertisedDryRun(t *testing.T) {
	for _, raw := range []string{"", `{"job_id":"x"}`, `{"dry_run":null}`} {
		job := &dryRunProbeJob{
			id: "test-probe-op-empty-params",
			params: struct {
				DryRun bool `json:"dry_run"`
			}{DryRun: true},
		}
		reg := maintReg(t)
		require.NoError(t, (&Server{}).registerMaintenanceJobOp(reg, job))
		def, ok := reg.Def(maintenanceOpID(job.ID()))
		require.True(t, ok)
		var params json.RawMessage
		if raw != "" {
			params = json.RawMessage(raw)
		}
		require.NoError(t, def.Run(context.Background(), params, &sdReporter{}))
		require.Equal(t, []bool{true}, job.runs, "params %q ran the job for real", raw)
	}
}

// A real chapter merge with no reviewed group list is refused at the door
// (400), before an operation is queued.
func TestRunMaintenanceJob_RealChapterMergeWithoutGroupsIs400(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()
	client := &taskstarttest.Client{}
	server.taskClient = client.Provider()
	w := postMaintenanceJob(t, server, "merge-chapter-groups", `{"dry_run": false}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body = %s", w.Code, w.Body.String())
	}
	require.Empty(t, client.Lines(), "a refused request started a run")
	w = postMaintenanceJob(t, server, "merge-chapter-groups", `{"dry_run": true}`)
	if w.Code != http.StatusAccepted {
		t.Fatalf("dry run: status = %d, want 202; body = %s", w.Code, w.Body.String())
	}
	// A whitespace-only body means "no parameters" (the advertised dry run),
	// as it does for every job; the validator must not 400 it.
	w = postMaintenanceJob(t, server, "merge-chapter-groups", "\n  ")
	if w.Code != http.StatusAccepted {
		t.Fatalf("whitespace body: status = %d, want 202; body = %s", w.Code, w.Body.String())
	}
}
