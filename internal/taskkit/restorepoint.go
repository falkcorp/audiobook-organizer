// file: internal/taskkit/restorepoint.go
// guid: 9ebc8a47-fbea-407e-90f7-73969d5bc036

package taskkit

import (
	"context"
	"log/slog"

	"github.com/falkcorp/mediacore/backup"
	"github.com/falkcorp/mediacore/tasks"
)

// PointCheckpoint is separate from progress, which workers may replace.
// An empty name records a refusal so later batches cannot take a mid-run point.
const PointCheckpoint = "books.restore_point"

type PointHandle struct {
	Name    string
	service backup.RestorePoints
	ctx     context.Context
}

// BeginPoint recovers a point published just before a crash, including for
// runs whose restart policy discards their progress checkpoints.
func BeginPoint(ctx context.Context, service backup.RestorePoints, id, reason string) PointHandle {
	h := PointHandle{ctx: ctx, service: service}
	if service == nil {
		slog.WarnContext(ctx, "Restore point service unavailable", "run", id, "reason", reason)
		return h
	}
	if id != "" {
		points, err := service.List(ctx)
		if err != nil {
			slog.WarnContext(ctx, "Could not look up restore point", "run", id, "error", err)
		}
		for _, p := range points {
			if p.RunID == id && p.Reason == reason {
				h.Name = p.Name
				return h
			}
		}
	}
	p, err := service.Take(ctx, id, reason)
	if err != nil {
		slog.WarnContext(ctx, "Continuing without restore point", "run", id, "error", err)
		return h
	}
	h.Name = p.Name
	return h
}

// RunPoint checkpoints before entering the writer. A scan child may inherit
// its parent's decision, including a refusal, from the trusted run ledger.
func RunPoint(rc *tasks.RC, service backup.RestorePoints, inherited *string) PointHandle {
	h := PointHandle{ctx: rc.Context(), service: service}
	ok, err := rc.RestoreAs(PointCheckpoint, &h.Name)
	if err != nil {
		slog.WarnContext(h.ctx, "Could not read restore point checkpoint", "error", err)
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
			slog.WarnContext(h.ctx, "Could not checkpoint restore point", "run", rc.RunID(), "error", err)
		}
	}
	return h
}

// End leaves failed or interrupted runs held for recovery and retention.
func (h PointHandle) End(failed bool) {
	if failed || h.Name == "" || h.service == nil || h.ctx.Err() != nil {
		return
	}
	if err := h.service.Release(context.WithoutCancel(h.ctx), h.Name); err != nil {
		slog.WarnContext(h.ctx, "Could not release restore point", "point", h.Name, "error", err)
	}
}

func (h PointHandle) Record(out map[string]any) {
	if h.Name != "" {
		out["restore_point"] = h.Name
	}
}
