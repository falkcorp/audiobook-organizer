// file: internal/taskkit/restorepoint.go
// guid: 9ebc8a47-fbea-407e-90f7-73969d5bc036

package taskkit

import (
	"context"
	"fmt"
	"time"

	"github.com/falkcorp/mediacore/backup"
	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// PointCheckpoint is separate from progress, which workers may replace.
// An empty name records a refusal so later batches cannot take a mid-run point.
const PointCheckpoint = "books.restore_point"

type PointHandle struct {
	Name    string
	taken   time.Time
	service backup.RestorePoints
	ctx     context.Context
}

// BeginPoint recovers a point published just before a crash, including for
// runs whose restart policy discards their progress checkpoints.
func BeginPoint(ctx context.Context, service backup.RestorePoints, id, reason string) PointHandle {
	h := PointHandle{ctx: ctx, service: service}
	if service == nil {
		logger.WarnCtx(ctx, "Restore point service unavailable", "run", id, "reason", reason)
		return h
	}
	if id != "" {
		points, err := service.List(ctx)
		if err != nil {
			logger.WarnCtx(ctx, "Could not look up restore point", "run", id, "error", err)
		}
		for _, p := range points {
			if p.RunID == id && p.Reason == reason {
				h.Name, h.taken = p.Name, p.TakenAt
				return h
			}
		}
	}
	p, err := service.Take(ctx, id, reason)
	if err != nil {
		logger.WarnCtx(ctx, "Continuing without restore point", "run", id, "error", err)
		return h
	}
	h.Name, h.taken = p.Name, p.TakenAt
	return h
}

// RunPoint checkpoints before entering the writer. A scan child may inherit
// its parent's decision, including a refusal, from the trusted run ledger.
func RunPoint(rc *tasks.RC, service backup.RestorePoints, inherited *string) PointHandle {
	h := PointHandle{ctx: rc.Context(), service: service}
	ok, err := rc.RestoreAs(PointCheckpoint, &h.Name)
	if err != nil {
		logger.WarnCtx(h.ctx, "Could not read restore point checkpoint", "error", err)
	}
	if ok && err == nil {
		return h
	}
	if inherited != nil {
		h.Name = *inherited
	} else {
		h = BeginPoint(h.ctx, service, string(rc.RunID()), string(rc.Kind()))
	}
	if service != nil {
		if err = rc.CheckpointAs(PointCheckpoint, h.Name); err == nil {
			err = rc.FlushCheckpoints()
		}
		if err != nil {
			logger.WarnCtx(h.ctx, "Could not checkpoint restore point", "run", rc.RunID(), "error", err)
		}
	}
	return h
}

type Thresholds struct {
	Min   int     `json:"fail_min"`
	Ratio float64 `json:"fail_ratio"`
}

type Offer struct {
	Point   string    `json:"point"`
	TakenAt time.Time `json:"taken_at"`
	Reason  string    `json:"reason"`
}

type Outcome struct {
	Attempted, Failed, Written int
	Err                        error
	Continue                   bool
}

func (o Outcome) Reason(t Thresholds) string {
	if t.Min <= 0 {
		t.Min = 10
	}
	if !(t.Ratio > 0 && t.Ratio <= 1) {
		t.Ratio = .2
	}
	if o.Err != nil && o.Written > 0 {
		return "Run stopped after writing changes"
	}
	if o.Failed >= t.Min && float64(o.Failed)/float64(max(o.Attempted, o.Failed)) >= t.Ratio {
		return fmt.Sprintf("%d of %d items failed", o.Failed, max(o.Attempted, o.Failed))
	}
	return ""
}

func (h PointHandle) Finish(read func() Thresholds, o Outcome) *Offer {
	if h.Name == "" || h.service == nil {
		return nil
	}
	var t Thresholds
	if read != nil {
		t = read()
	}
	reason := o.Reason(t)
	if reason == "" {
		if !o.Continue && o.Err == nil {
			h.End(false)
		}
		return nil
	}
	if !h.end(true) {
		return nil
	}
	if h.taken.IsZero() {
		points, err := h.service.List(context.WithoutCancel(h.ctx))
		if err != nil {
			return nil
		}
		for _, p := range points {
			if p.Name == h.Name {
				h.taken = p.TakenAt
				break
			}
		}
	}
	return &Offer{h.Name, h.taken, reason}
}

// End pins a big failure. Later batches must never release an earlier pin.
func (h PointHandle) End(failed bool) {
	h.end(failed)
}

func (h PointHandle) end(failed bool) bool {
	if h.Name == "" || h.service == nil {
		return false
	}
	ctx := context.WithoutCancel(h.ctx)
	var err error
	if failed {
		err = h.service.Pin(ctx, h.Name, 7*24*time.Hour)
	} else {
		if h.ctx.Err() != nil {
			return false
		}
		points, e := h.service.List(ctx)
		if e != nil {
			return false
		}
		for _, p := range points {
			if p.Name == h.Name && p.Status == "pinned" {
				return false
			}
		}
		err = h.service.Release(ctx, h.Name)
	}
	if err != nil {
		logger.WarnCtx(ctx, "Could not finalize restore point", "point", h.Name, "error", err)
	}
	return err == nil
}

func (h PointHandle) Record(out map[string]any) {
	if h.Name != "" {
		out["restore_point"] = h.Name
	}
}
