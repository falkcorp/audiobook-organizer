// file: internal/server/maintenance_job_op_head_test.go
// guid: 401b2a50-22fb-4f86-b0ee-dabf5161fc0f

package server

// HEAD's per-job maintenance op defs, moved out of the server's boot
// registration at the tasks flip (F5-18 step 4b): production registers none of
// them, and the run route's start reaches the job's native kind through the
// registry's forward. This package's HEAD-mode fixtures (a server built off
// the flip, driving a job through HEAD's registry and reading its v2 row) still
// boot with them, through the init below, until step 4c converts them.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/previewtest"
	"log/slog"

	"github.com/falkcorp/audiobook-organizer/internal/maintenance"
	maintjobs "github.com/falkcorp/audiobook-organizer/internal/maintenance/jobs"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"

	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
)

// maintenanceJobOpParams is what a maintenance run carries in its v2 row.
//
// legacy_op_id is GONE. It held the id of a v1 operations row the dispatcher
// minted alongside the enqueue, and that row is no longer created. Dropping the
// field changes the params byte-shape, which has one bounded effect across the
// deploy: EnqueueOp's dedupe compares a fresh request against the params of any
// ACTIVE op, and sameParamsIgnoringLegacyID takes its key-wise path only when
// BOTH sides carry the key. A request arriving while a pre-deploy run is still
// in flight therefore falls to the exact comparison, does not match, and queues a
// second run instead of merging. The def's ConcurrencyKey still serializes the
// two, so this costs a redundant run in a window that closes when the last
// pre-deploy run finishes — the same safe direction the byte-equality rule
// already chose.
//
// JobID is still written and is currently read by nothing: the job is captured in
// the Run closure, and EnqueueOp's dedupe is scoped to a single def
// (registry.go, `if op.DefID != defID { continue }`) so it cannot conflate two
// jobs whatever the params say. It is kept as the human-readable record in a
// params blob an operator reads while debugging, NOT for the reason previously
// stated here — that comment justified it by resume reading params written by an
// older build through operations.SaveParams / LoadParams, and both of those call
// sites were deleted with the v1 minter.
//
// Force is read by the job, not by this file. It exists here because this struct
// IS the params byte-shape: the dispatcher marshals it, EnqueueOp persists it on
// the v2 row, and the Run closure below hands those same bytes to the job through
// maintenance.WithRawParams. A field absent from this struct is dropped at the
// dispatcher and can never reach a job at all, which is exactly why
// recompute-book-aggregates' Force was inert while two of its operator-facing
// messages advertised it.
//
// Plain bool, not *bool. DryRun needs the pointer because its zero value is the
// DESTRUCTIVE one and "omitted" has to be distinguishable from "false"; Force's
// zero value is the safe one, so omitted and false may collapse.
//
// Adding the key changes the params byte-shape, which EnqueueOp's dedupe compares.
// legacy_op_id is gone, so sameParamsIgnoringLegacyID's key-wise path is never
// taken and the comparison is exact bytes: a force request and a non-force request
// for the same job now differ and QUEUE instead of merging. That is the direction
// required — a forced re-run must not be silently swallowed by an in-flight
// ordinary run that is about to short-circuit on the sentinel.
type maintenanceJobOpParams struct {
	JobID  string `json:"job_id"`
	DryRun bool   `json:"dry_run"`
	Force  bool   `json:"force"`
}

// RegisterMaintenanceJobOps adds the run shell of every maintenance job.
func (s *Server) RegisterMaintenanceJobOps(reg *headops.Registry) error {
	for _, job := range maintenance.All() {
		if err := s.registerMaintenanceJobOp(reg, job); err != nil {
			return err
		}
	}
	return nil
}

// registerMaintenanceJobOp registers the OperationDef for a single job.
func (s *Server) registerMaintenanceJobOp(reg *headops.Registry, job maintenance.MaintenanceJob) error {
	policy := job.Policy()
	jobID := job.ID()

	return reg.RegisterOp(headops.OperationDef{
		ID:      maintenanceOpID(jobID),
		Preview: maintenanceJobPreview(job, policy),
		Timeout: policy.Timeout,
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
			// Params may legitimately be empty (a requeue re-enqueues with nil)
			// or lack dry_run. Either way the run takes the dry_run the job
			// ADVERTISES, exactly as the HTTP dispatcher does -- never Go's zero
			// value, which is the destructive one. The zero value used to apply
			// here, so any path that reached this closure without the
			// dispatcher's resolved params (a requeue, a resume, a direct
			// enqueue) ran a dry-run-default job for real.
			//
			// Both spellings are read, as the opmode contract promises every op:
			// a direct enqueue carrying {"dryRun":false} used to fall to the
			// advertised default (true for 32 of 38 jobs) and silently preview.
			// A request that sends both with different values fails here and the
			// job never runs.
			var p maintenanceJobOpParams
			var dry opmode.DryRunParams
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &p); err != nil {
					return fmt.Errorf("%s: decode params: %w", maintenanceOpID(jobID), err)
				}
				if err := json.Unmarshal(rawParams, &dry); err != nil {
					return fmt.Errorf("%s: decode params: %w", maintenanceOpID(jobID), err)
				}
			}
			resolved, err := opmode.ResolveDryRunDefault(maintenanceOpID(jobID), dry.DryRun, dry.DryRunCamel, maintjobs.AdvertisedDryRunDefault(job))
			if err != nil {
				return err
			}
			p.DryRun = resolved

			store := s.storeForWiring()

			// The correlation id for everything this run records OUTSIDE its own
			// v2 row: the activity entries below and the per-item results the jobs
			// that call maintenance.OperationIDFromCtx write via
			// CreateOperationResult.
			//
			// This is the run's OWN v2 id. It used to be p.LegacyOpID, the id of a
			// v1 operations row the dispatcher minted alongside the enqueue -- a row
			// that no longer exists. All three of those stores are keyed by an
			// operation id STRING with no foreign key to any operations row, so
			// re-keying them here IS the whole migration for them; nothing has to be
			// moved or backfilled. It also fixes what the legacy id never did: these
			// records now name an operation an operator can actually look up.
			//
			// Same shape as maintenance.window, which made this move first
			// (scheduler_maintenance_window_op.go, deleted at the F5-18 flip).
			opID := taskkit.OpID(reporter)

			// Warn BEFORE the id is threaded into ctx, not merely before the
			// activity summary. An empty id disables far more than the summary:
			// the eight jobs that read maintenance.OperationIDFromCtx all guard
			// their result writes with `if opID != ""`, so an empty id makes
			// CreateOperationResult/GetOperationResults no-op, the operator-facing
			// result routes return an empty set, and any job keying a resume
			// skip-set off those results silently redoes its whole input. None of
			// that surfaces as an error anywhere, which is precisely why it has to
			// be said out loud here.
			if opID == "" {
				slog.Warn("maintenance job has no operation id; per-item results, "+
					"the activity summary, and resume skip-sets are all disabled for this run",
					"jobID", jobID)
			}

			ctx = maintenance.WithOperationID(ctx, opID)

			// The run's own params, verbatim, for the jobs that take a custom
			// parameter. Run's signature carries only dryRun, so without this a
			// job's other params have no route in: the side-table read path
			// (store.GetOperationParams) lost its writer when the v1 minter was
			// retired and now returns nothing on this path. See
			// maintenance.WithRawParams.
			//
			// rawParams, not a re-marshal of p: p is lossy by construction — it
			// decodes only the keys this struct declares — and a job decoding its
			// own shape must see what the operator actually sent.
			ctx = maintenance.WithRawParams(ctx, rawParams)

			// The run's structured result payload, for jobs that produce one
			// (scan-/merge-chapter-groups). It lands on the v2 row, which is what
			// GET /operations/:id/result serves; ReporterSetResult errors rather
			// than dropping it when the reporter cannot persist results.
			ctx = maintenance.WithResultSetter(ctx, func(v any) error {
				return headops.ReporterSetResult(reporter, v)
			})

			progress := registryProgressAdapter{r: reporter}
			adapter := &maintenance.ProgressAdapter{Ops: progress}

			// Execute the job synchronously in this Run closure.
			runErr := job.Run(ctx, store, adapter, p.DryRun)
			if errors.Is(runErr, maintenance.ErrContinueInPlace) {
				runErr = fmt.Errorf("%w: %w", headops.ErrContinueInPlace, runErr)
			}
			return runErr
		},
	})
}

// maintenanceJobPreview is how a job's op previews. A job that advertises
// dry_run=true by default previews with dry_run, which the run closure above
// decodes into opmode.DryRunParams (both spellings) and hands to job.Run;
// /api/v3/ops writes it, and every other mode key the job's own params type
// decodes when the job names that type in policy.Params
// (repoint-version-primary: dry_run and apply, because its Run writes only
// when apply && !dry_run). A job that advertises dry_run=false ignores the flag
// (the read-only report jobs) and declares no preview.
//
// What checks this: TestMaintenanceJobs_PreviewByDefault checks only that each
// job's DefaultParams advertise dry_run=true; it does not run a job. Whether a
// job really writes nothing under the preview params is checked per job by
// behavioural tests (TestPreviewBehaviour_RepointVersionPrimary for the one
// job with a second mode key); for the dry_run-only jobs it rests on the run
// closure handing job.Run the resolved dry_run.
func maintenanceJobPreview(job maintenance.MaintenanceJob, policy maintenance.ExecutionPolicy) previewtest.PreviewSpec {
	if !maintjobs.AdvertisedDryRunDefault(job) {
		return previewtest.PreviewSpec{}
	}
	if policy.Params != nil {
		return previewtest.PreviewSpec{Params: policy.Params}
	}
	return previewtest.PreviewSpec{Params: opmode.DryRunParams{}}
}

func init() {
	addOpRegistrar(func(s *Server, reg *headops.Registry) error { return s.RegisterMaintenanceJobOps(reg) })
}
