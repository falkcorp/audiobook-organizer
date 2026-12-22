// file: internal/server/handlers/repairs/ready.go
// guid: ce9054c1-bb03-4dd6-af14-168a168549fb

package repairs

import (
	"context"
	"sync"

	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

// planReady reports whether a completed trial still waits on a person: it has
// rows to apply, and no apply was started after it. Applying starts a fresh
// trial, so an apply newer than the trial means its rows were already dealt with.
func planReady(plan, apply *OpRef) bool {
	if plan == nil || plan.Applicable == nil || *plan.Applicable == 0 {
		return false
	}
	return apply == nil || apply.QueuedAt.Before(plan.QueuedAt)
}

// readyCache remembers, per fixer, the verdict for one pair of runs. Finished
// runs never change, and under core a plan's summary costs a read of all its
// rows, which a 60-second badge poll must not repeat.
type readyCache struct {
	mu   sync.Mutex
	seen map[string]readyVerdict
}

type readyVerdict struct {
	plan, last, apply string
	ready             bool
}

// CountReady is how many fixers GET /repairs marks Ready. It checks no
// permission: only the owner's queue summary calls it.
func (h *Handler) CountReady(ctx context.Context) (int, error) {
	if h.ops == nil || h.fixers == nil {
		return 0, nil
	}
	n := 0
	for _, f := range h.fixers.List() {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if repairs.IsPlanOnly(f) {
			continue
		}
		if h.fixerReady(ctx, f.ID()) {
			n++
		}
	}
	// A deadline that hit during the last read left that fixer unread.
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return n, nil
}

func (h *Handler) fixerReady(ctx context.Context, id string) bool {
	now := readyVerdict{
		plan:  h.pointer(repairs.LastCompletedPlanKey(id)),
		last:  h.pointer(repairs.LastPlanKey(id)),
		apply: h.pointer(repairs.LastApplyKey(id)),
	}
	if now.plan == "" && now.last == "" {
		return false
	}
	h.ready.mu.Lock()
	was, ok := h.ready.seen[id]
	h.ready.mu.Unlock()
	if ok && was.plan == now.plan && was.last == now.last && was.apply == now.apply {
		return was.ready
	}
	ref := func(key string) *OpRef {
		if h.core != nil {
			return h.coreRef(ctx, id, key)
		}
		return h.headRef(key, func(string) string { return "" })
	}
	// Under core the completed-plan pointer moves when the newest plan is read
	// (coreRef), so read that first, as ListFixers does.
	last := ref(repairs.LastPlanKey(id))
	plan := ref(repairs.LastCompletedPlanKey(id))
	now.ready = planReady(plan, ref(repairs.LastApplyKey(id)))
	// A plan still running will finish under the same id: ask again next time.
	// So will one whose rows could not be read (the summary's deadline hit):
	// remembering that as "not ready" hid the fixer until its next trial.
	if last == nil || last.CompletedAt == nil || plan == nil || plan.Applicable == nil || ctx.Err() != nil {
		return now.ready
	}
	now.plan = h.pointer(repairs.LastCompletedPlanKey(id))
	h.ready.mu.Lock()
	if h.ready.seen == nil {
		h.ready.seen = map[string]readyVerdict{}
	}
	h.ready.seen[id] = now
	h.ready.mu.Unlock()
	return now.ready
}

// pointer is the run id a last-run setting names, or "".
func (h *Handler) pointer(key string) string {
	st, err := h.ops.GetSetting(key)
	if err != nil || st == nil {
		return ""
	}
	return st.Value
}
