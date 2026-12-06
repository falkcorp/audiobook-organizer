// file: internal/server/handlers/repairs/core_lane.go
// version: 1.0.1
// guid: 2a7c5e91-4d08-4b63-9f1a-8e3b6d0c7f45
// last-edited: 2026-12-06

package repairs

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"net/http"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"

	"github.com/falkcorp/mediacore/tasks"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/httputil"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers/corerun"
)

// Under the tasks flip (F5-18) a fixer's plan and apply are runs of its native
// kind (repairs.KindPrefix + fixer id, internal/repairs/kinds.go) on core's
// executor, and HEAD's repairs.plan / repairs.apply operations are gone. The
// lane's routes keep their paths and wire shapes and answer from those runs:
//
//   - a plan is a Preview run; its operation_id is the run id;
//   - its rows are the plan run's stored rows (PlanFromRows), paged as before;
//   - an apply is core's approval of the plan run for the picked rows, which
//     starts the Live apply run; a plan is approved once, so a second apply of
//     the same trial is refused with 409 and the lane re-runs the trial. The
//     lane starts that fresh trial itself right after the approval (it queues
//     behind the apply on the kinds' shared concurrency key), as HEAD's apply
//     did after it wrote, and names it in the apply result (replan_op_id);
//   - an apply is always live: the plan is the preview, so dry_run true (or
//     omitted) is refused with 400 instead of re-checking rows;
//   - the owner's single-row apply has no native equivalent yet (the native
//     shell never lifts the owner-only guard) and answers 409.

// CoreLane is what the lane needs from core under the flip: the books
// module's task client (Start, Get, and its plan approval) and its own-kinds
// run-store handle (Rows, Marks, Params).
type CoreLane interface {
	Start(ctx context.Context, kind tasks.Kind, req tasks.StartRequest) (tasks.RunRef, error)
	Get(ctx context.Context, id tasks.RunID) (tasks.RunView, error)
	ApprovePlan(ctx context.Context, id tasks.RunID, a tasks.ApproveRequest) (tasks.RunRef, error)
	Rows(ctx context.Context, id tasks.RunID) iter.Seq2[tasks.Row, error]
	Marks(ctx context.Context, id tasks.RunID) iter.Seq2[string, error]
	// Params is a run's stored params (the fixer params of a plan run).
	Params(ctx context.Context, id tasks.RunID) (json.RawMessage, error)
}

// WithCoreLane serves the lane from core's runs (see above). nil keeps HEAD's
// operations.
func (h *Handler) WithCoreLane(lane CoreLane) *Handler {
	h.core = lane
	return h
}

// NativeApplyKey is the settings key of the last native apply the lane started
// for fixerID: what the run's result needs and the run does not store (the
// rows the person picked, the plan, the refresh trial). One per fixer: the
// lane reads the result of the apply it just started, and an older apply's
// result reports its applied rows only.
func NativeApplyKey(fixerID string) string { return "repairs_native_last_apply:" + fixerID }

// nativeApplyRecord is NativeApplyKey's value.
type nativeApplyRecord struct {
	Run         string   `json:"run"`
	PlanRun     string   `json:"plan_run"`
	RowIDs      []string `json:"row_ids"`
	ReplanRun   string   `json:"replan_run,omitempty"`
	ReplanError string   `json:"replan_error,omitempty"`
}

// coreKind is fixerID's native kind.
func coreKind(fixerID string) tasks.Kind { return tasks.Kind(repairs.KindPrefix + fixerID) }

// planCache holds the rows of finished plan runs: a succeeded plan's rows
// never change, and the lane pages one plan many times. Bounded: past
// maxCachedPlans it starts over.
type planCache struct {
	mu    sync.Mutex
	plans map[tasks.RunID]*repairs.PlanResult
}

const maxCachedPlans = 16

func (pc *planCache) get(id tasks.RunID) *repairs.PlanResult {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	return pc.plans[id]
}

func (pc *planCache) put(id tasks.RunID, p *repairs.PlanResult) {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	if pc.plans == nil || len(pc.plans) >= maxCachedPlans {
		pc.plans = map[tasks.RunID]*repairs.PlanResult{}
	}
	pc.plans[id] = p
}

// coreRef is lastRun's pointer under the flip: the run named by the setting,
// read from core. A run the caller may not view, or one that is gone, leaves
// it unset.
func (h *Handler) coreRef(c *gin.Context, fixerID, key string) *OpRef {
	st, err := h.ops.GetSetting(key)
	if err != nil || st == nil || !corerun.PlainID(st.Value) {
		return nil
	}
	ctx := c.Request.Context()
	v, err := h.core.Get(ctx, tasks.RunID(st.Value))
	if err != nil || v.Kind != coreKind(fixerID) {
		return nil
	}
	ref := &OpRef{OperationID: string(v.ID), Status: corerun.Status(v.State), QueuedAt: v.Created}
	if !v.Finished.IsZero() {
		fin := v.Finished
		ref.CompletedAt = &fin
	}
	if v.State.Terminal() && v.State != tasks.StateSucceeded {
		ref.Error = v.Reason
	}
	rec := h.nativeApply(fixerID)
	if v.Mode == tasks.ModePreview {
		ref.AfterApply = rec != nil && rec.ReplanRun == string(v.ID)
		if v.State == tasks.StateSucceeded {
			if p, err := h.corePlan(ctx, v); err == nil {
				total, applicable := p.Total, p.Applicable
				ref.Total, ref.Applicable, ref.SkippedByKind = &total, &applicable, p.SkippedByKind
			}
			// The newest completed trial, which GET /repairs returns as
			// last_completed_plan: HEAD's plan op wrote it when it finished.
			if key == repairs.LastPlanKey(fixerID) {
				h.setPointer(repairs.LastCompletedPlanKey(fixerID), string(v.ID))
			}
		}
		return ref
	}
	if v.State.Terminal() {
		dry := false
		ref.DryRun = &dry
		ref.ByOutcome = h.nativeApplyResult(ctx, fixerID, v).ByOutcome
	}
	return ref
}

// corePlan is the plan of a succeeded plan run v, from its stored rows.
func (h *Handler) corePlan(ctx context.Context, v tasks.RunView) (*repairs.PlanResult, error) {
	if p := h.plans.get(v.ID); p != nil {
		return p, nil
	}
	var stored []tasks.Row
	for row, err := range h.core.Rows(ctx, v.ID) {
		if err != nil {
			return nil, err
		}
		stored = append(stored, row)
	}
	p, err := repairs.PlanFromRows(string(v.Kind[len(repairs.KindPrefix):]), nil, v.Finished, stored)
	if err != nil {
		return nil, err
	}
	h.plans.put(v.ID, p)
	return p, nil
}

// loadCorePlan is loadPlan under the flip: runID must be a succeeded plan run
// of fixerID's kind, with HEAD's answers for each way it is not.
func (h *Handler) loadCorePlan(c *gin.Context, runID, fixerID string) (*repairs.PlanResult, tasks.RunView, bool) {
	if !corerun.PlainID(runID) {
		httputil.RespondWithNotFound(c, "repair plan", runID)
		return nil, tasks.RunView{}, false
	}
	ctx := c.Request.Context()
	v, err := h.core.Get(ctx, tasks.RunID(runID))
	switch {
	case errors.Is(err, tasks.ErrRunNotFound), errors.Is(err, tasks.ErrNotPermitted):
		httputil.RespondWithNotFound(c, "repair plan", runID)
		return nil, v, false
	case err != nil:
		httputil.InternalError(c, "failed to read repair plan", err)
		return nil, v, false
	case v.Kind != coreKind(fixerID):
		httputil.RespondWithBadRequest(c, repairs.ErrPlanOtherFixer.Error())
		return nil, v, false
	case v.Mode != tasks.ModePreview:
		httputil.RespondWithBadRequest(c, repairs.ErrNotAPlan.Error())
		return nil, v, false
	case v.State != tasks.StateSucceeded:
		httputil.RespondWithConflict(c, repairs.ErrPlanNotComplete.Error()+" (status "+corerun.Status(v.State)+")")
		return nil, v, false
	}
	p, err := h.corePlan(ctx, v)
	switch {
	case err == nil:
		return p, v, true
	case repairs.PlanNeedsRerun(err):
		respondPlanNeedsRerun(c, err)
	default:
		httputil.InternalError(c, "failed to read repair plan rows", err)
	}
	return nil, v, false
}

// startCorePlan is StartPlan under the flip: a Preview run of the fixer's kind.
func (h *Handler) startCorePlan(c *gin.Context, f repairs.Fixer, params json.RawMessage) {
	if string(params) == "null" {
		params = nil
	}
	ref, err := h.core.Start(c.Request.Context(), coreKind(f.ID()), tasks.StartRequest{
		Mode: tasks.ModeRequestPreview, Params: params, Trigger: tasks.TriggerManual})
	if err != nil {
		respondCoreError(c, "start the trial", err)
		return
	}
	h.setPointer(repairs.LastPlanKey(f.ID()), string(ref.ID))
	h.respondStarted(c, ref, repairs.PlanOpID, f.ID())
}

// startCoreApply is StartApply under the flip: core's approval of the plan run
// for the picked rows, which starts the apply run, then a fresh trial.
func (h *Handler) startCoreApply(c *gin.Context, f repairs.Fixer, req ApplyRequest) {
	if req.DryRun == nil || *req.DryRun {
		httputil.RespondWithBadRequest(c, "a dry-run apply is not available: the trial is the preview; send dry_run:false to apply")
		return
	}
	_, plan, ok := h.loadCorePlan(c, req.PlanOpID, f.ID())
	if !ok {
		return
	}
	ctx := c.Request.Context()
	ref, err := h.core.ApprovePlan(ctx, plan.ID, tasks.ApproveRequest{Rows: req.RowIDs})
	if err != nil {
		respondCoreError(c, "apply", err)
		return
	}
	rec := nativeApplyRecord{Run: string(ref.ID), PlanRun: string(plan.ID), RowIDs: req.RowIDs}
	// The fresh trial queues behind the apply (one concurrency key for every
	// repairs kind), so it plans after the writes, as HEAD's after-apply plan
	// did. Same fixer params as the plan the rows came from.
	params, err := h.core.Params(ctx, plan.ID)
	if err == nil {
		var replan tasks.RunRef
		replan, err = h.core.Start(ctx, coreKind(f.ID()), tasks.StartRequest{
			Mode: tasks.ModeRequestPreview, Params: params, Trigger: tasks.TriggerManual})
		if err == nil {
			rec.ReplanRun = string(replan.ID)
			h.setPointer(repairs.LastPlanKey(f.ID()), rec.ReplanRun)
		}
	}
	if err != nil {
		rec.ReplanError = err.Error()
	}
	if raw, err := json.Marshal(rec); err == nil {
		h.setPointer(NativeApplyKey(f.ID()), string(raw))
	}
	h.setPointer(repairs.LastApplyKey(f.ID()), string(ref.ID))
	h.respondStarted(c, ref, repairs.ApplyOpID, f.ID())
}

// respondStarted answers a started run as HEAD's enqueue did (202).
func (h *Handler) respondStarted(c *gin.Context, ref tasks.RunRef, defID, fixerID string) {
	resp := StartedResponse{OperationID: string(ref.ID), DefID: defID, FixerID: fixerID, Status: "queued", Deduped: ref.Existing}
	if ref.Existing {
		if v, err := h.core.Get(c.Request.Context(), ref.ID); err == nil {
			resp.Status = corerun.Status(v.State)
		}
	}
	c.JSON(http.StatusAccepted, gin.H{"data": resp})
}

// setPointer records a settings value, best effort (as enqueue does).
func (h *Handler) setPointer(key, value string) {
	if h.ops == nil {
		return
	}
	if err := h.ops.SetSetting(key, value, "string", false); err != nil {
		logger.New("repairs").Warn("repairs: pointer not recorded: key=%s err=%s",
			logger.SanitizeLogValue(key), logger.SanitizeLogValue(err.Error()))
	}
}

// nativeApply is the fixer's last native apply record, nil when none.
func (h *Handler) nativeApply(fixerID string) *nativeApplyRecord {
	if h.ops == nil {
		return nil
	}
	return nativeApplyOf(h.ops, fixerID)
}

// SettingsReader reads a settings value (the lane's pointers).
type SettingsReader interface {
	GetSetting(key string) (*database.Setting, error)
}

func nativeApplyOf(settings SettingsReader, fixerID string) *nativeApplyRecord {
	st, err := settings.GetSetting(NativeApplyKey(fixerID))
	if err != nil || st == nil || st.Value == "" {
		return nil
	}
	var rec nativeApplyRecord
	if json.Unmarshal([]byte(st.Value), &rec) != nil {
		return nil
	}
	return &rec
}

// nativeApplyResult is the ApplyResult of apply run v.
func (h *Handler) nativeApplyResult(ctx context.Context, fixerID string, v tasks.RunView) *repairs.ApplyResult {
	return nativeApplyResultOf(ctx, h.core, h.ops, fixerID, v)
}

// nativeApplyResultOf is the ApplyResult of apply run v. The rows the person
// picked are known for the fixer's last apply only; for an older one the
// result lists the rows it applied.
func nativeApplyResultOf(ctx context.Context, lane CoreLane, settings SettingsReader, fixerID string, v tasks.RunView) *repairs.ApplyResult {
	marked := map[string]bool{}
	var markedIDs []string
	for id, err := range lane.Marks(ctx, v.ID) {
		if err != nil {
			break
		}
		marked[id] = true
		markedIDs = append(markedIDs, id)
	}
	a := repairs.NativeApply{FixerID: fixerID, PlanRun: string(v.PlanRef), Requested: markedIDs, State: v.State, Marked: marked}
	if settings != nil {
		if rec := nativeApplyOf(settings, fixerID); rec != nil && rec.Run == string(v.ID) {
			a.Requested, a.ReplanRun, a.ReplanError = rec.RowIDs, rec.ReplanRun, rec.ReplanError
		}
	}
	return repairs.NativeApplyResult(a)
}

// CoreApplyResult is the result of a native repairs apply run, for the
// operation result route (GET /operations/:id/result) under the flip. v is the
// run as the caller read it; ok is false when it is not a Live run of a
// repairs kind.
func CoreApplyResult(ctx context.Context, lane CoreLane, settings SettingsReader, v tasks.RunView) (res *repairs.ApplyResult, ok bool) {
	fixerID, isRepairs := strings.CutPrefix(string(v.Kind), repairs.KindPrefix)
	if lane == nil || !isRepairs || fixerID == "" || v.Mode != tasks.ModeLive {
		return nil, false
	}
	return nativeApplyResultOf(ctx, lane, settings, fixerID, v), true
}

// CoreApplyResult is the package CoreApplyResult for run id, read as the
// caller may read it.
func (h *Handler) CoreApplyResult(ctx context.Context, id string) (*repairs.ApplyResult, bool) {
	if h.core == nil || !corerun.PlainID(id) {
		return nil, false
	}
	v, err := h.core.Get(ctx, tasks.RunID(id))
	if err != nil {
		return nil, false
	}
	var settings SettingsReader
	if h.ops != nil {
		settings = h.ops
	}
	return CoreApplyResult(ctx, h.core, settings, v)
}

// respondCoreError answers a refusal from core as the task routes do.
func respondCoreError(c *gin.Context, what string, err error) {
	switch {
	case errors.Is(err, tasks.ErrNotPermitted):
		httputil.RespondWithForbidden(c, what+": not permitted")
	case errors.Is(err, tasks.ErrRowNotInPlan):
		httputil.RespondWithBadRequest(c, err.Error())
	case errors.Is(err, tasks.ErrPlanDecided), errors.Is(err, tasks.ErrPlanRejected):
		httputil.RespondWithError(c, http.StatusConflict,
			"this trial was already applied; run the trial again to apply more rows", PlanNeedsRerunCode)
	case errors.Is(err, tasks.ErrPlanTooOld), errors.Is(err, tasks.ErrPlanInvalid):
		httputil.RespondWithError(c, http.StatusConflict, err.Error()+"; run the trial again", PlanNeedsRerunCode)
	case errors.Is(err, tasks.ErrRunNotFound):
		httputil.RespondWithNotFound(c, "repair run", "")
	default:
		httputil.InternalError(c, what+" failed", err)
	}
}
