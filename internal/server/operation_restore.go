// file: internal/server/operation_restore.go
// guid: 721d6281-92ec-4c79-8910-a247c5fd5aa1

package server

import (
	"strings"

	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/config"
	coreauth "github.com/falkcorp/mediacore/auth"
	"github.com/falkcorp/mediacore/httpapi"
	"github.com/falkcorp/mediacore/rbac"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers/corerun"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
	"github.com/falkcorp/mediacore/backup"
	"github.com/falkcorp/mediacore/storage"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/gin-gonic/gin"
)

func count(out map[string]any, keys ...string) int {
	n := 0
	for _, k := range keys {
		switch v := out[k].(type) {
		case int:
			n += v
		case int64:
			n += int(v)
		}
	}
	return n
}

// operationChangeReader reads one run's journaled changes.
type operationChangeReader interface {
	GetOperationChanges(operationID string) ([]*database.OperationChange, error)
}

func (s *Server) finishPoint(rc *tasks.RC, h taskkit.PointHandle, o taskkit.Outcome) *taskkit.Offer {
	if h.Name != "" && o.Err != nil && o.Written == 0 && s.restoreChanges != nil {
		changes, err := s.restoreChanges.GetOperationChanges(string(rc.RunID()))
		if err == nil {
			o.Written = len(changes)
		}
	}
	offer := h.Finish(s.restoreThresholds, o)
	if offer != nil {
		rc.ClosingSummary(offer.Reason + ". Restore available")
	}
	return offer
}

func (s *Server) finishMap(rc *tasks.RC, h taskkit.PointHandle, out map[string]any, o taskkit.Outcome) {
	if offer := s.finishPoint(rc, h, o); offer != nil {
		out["restore_offer"] = offer
	}
}

type pointResult struct {
	Point string         `json:"restore_point"`
	Offer *taskkit.Offer `json:"restore_offer"`
}

// Read only the executor's stored result. The request never supplies a point name.
func (r coreOpRuns) record(ctx context.Context, v tasks.RunView) (json.RawMessage, error) {
	q := tasks.RunQuery{Kinds: []tasks.Kind{v.Kind}, RunFilter: tasks.RunFilter{Since: v.Created, Limit: 1000}}
	for {
		n := 0
		for rec, err := range r.lane.rows().List(ctx, q) {
			if err != nil {
				return nil, err
			}
			if rec.ID == v.ID {
				return rec.Result, nil
			}
			q.After = rec.ID
			n++
		}
		if n < q.Limit {
			return nil, tasks.ErrRunNotFound
		}
	}
}

func (r coreOpRuns) liveResult(ctx context.Context, raw json.RawMessage) json.RawMessage {
	var result pointResult
	if json.Unmarshal(raw, &result) != nil || result.Offer == nil {
		return raw
	}
	if r.points != nil && result.Point == result.Offer.Point {
		points, err := r.points.List(ctx)
		if err == nil {
			for _, p := range points {
				if p.Name == result.Point && p.Status == "pinned" && p.TakenAt.Equal(result.Offer.TakenAt) {
					return raw
				}
			}
		}
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return nil
	}
	delete(fields, "restore_offer")
	data, _ := json.Marshal(fields)
	return data
}

func (s *Server) restoreTarget(c *gin.Context) (backup.PointPreview, bool) {
	var zero backup.PointPreview
	id := c.Param("id")
	if s.restorePoints == nil || s.taskClient == nil || s.taskRows == nil || s.store == nil {
		c.JSON(503, gin.H{"error": "restore unavailable"})
		return zero, false
	}
	ctx := c.Request.Context()
	runs := coreOpRuns{lane: coreRepairsLane{client: s.taskClient, rows: s.taskRows}}
	v, err := runs.get(ctx, id)
	if err != nil || !v.State.Terminal() {
		c.JSON(404, gin.H{"error": "finished run not found"})
		return zero, false
	}
	raw, err := runs.record(ctx, v)
	var result pointResult
	if err != nil || json.Unmarshal(raw, &result) != nil || result.Offer == nil || result.Point == "" || result.Point != result.Offer.Point {
		c.JSON(410, gin.H{"error": "no restore offer"})
		return zero, false
	}
	p, err := s.restorePoints.PreviewRestoreFromPoint(ctx, result.Point)
	if err != nil {
		restoreError(c, err)
		return zero, false
	}
	if p.Status != "pinned" || p.Name != result.Point || !p.TakenAt.Equal(result.Offer.TakenAt) || !s.pointInChain(ctx, v, p.RunID) {
		c.JSON(410, gin.H{"error": "restore point unavailable"})
		return zero, false
	}
	return p, true
}

// maxPointChain bounds how far pointInChain walks a scan-process run's
// parents: each batch enqueues the next, so a long queue is a long chain.
const maxPointChain = 256

// pointInChain reports that the restore point taken by run pointRun is v's
// own: v took it, or v is a scan-process batch whose chain of parents leads
// to the run that took it (scanPoint hands a batch its parent's point, never
// one named in its parameters). A point another run took, which a crafted or
// stale result could name, is not v's to restore.
func (s *Server) pointInChain(ctx context.Context, v tasks.RunView, pointRun string) bool {
	if pointRun == "" {
		return false
	}
	if string(v.ID) == pointRun {
		return true
	}
	if v.Kind != scanProcessKind {
		return false
	}
	client := s.taskClient()
	cur := v
	for range maxPointChain {
		if cur.Parent == "" {
			return false
		}
		if string(cur.Parent) == pointRun {
			return true
		}
		next, err := client.Get(ctx, cur.Parent)
		if err != nil {
			return false
		}
		cur = next
	}
	return false
}

// restoreProof judges the request the way core's own restore routes do
// before they mint backup.RestoreProof (backuphttp's authorise and
// restoreCtx): core:admin, an interactive credential, and the owner's
// assurance while an owner is configured (else interactive plus core:admin).
// The route's gates already demand the same; repeating the judgement here on
// the request's principal means the proof records what was checked, and a
// mount that skipped a gate is refused rather than handed an owner proof.
func restoreProof(ctx context.Context) (context.Context, error) {
	p, _ := coreauth.PrincipalFrom(ctx)
	d := httpapi.Authorize(httpapi.AuthzRequest{
		Perm: rbac.Need(rbac.CoreAdmin), Guards: httpapi.Guards{Interactive: true, Owner: true}, Principal: p,
	}, httpapi.AuthzOptions{OwnerRequired: strings.TrimSpace(config.Snapshot().OwnerEmail) != ""})
	if d.Refusal != nil {
		return nil, d.Refusal
	}
	if p.User == nil {
		return nil, httpapi.UserRequired(p)
	}
	admin := p.Perms != nil && p.Perms.Has(rbac.CoreAdmin) && p.Perms.Satisfies(rbac.Need(rbac.CoreAdmin))
	return backup.WithRestoreProof(ctx, backup.RestoreProof{Owner: true, Admin: admin}), nil
}

func restoreError(c *gin.Context, err error) {
	code := http.StatusInternalServerError
	switch {
	case errors.Is(err, storage.ErrCheckpointGone):
		code = http.StatusGone
	case errors.Is(err, storage.ErrSwapPending):
		code = http.StatusConflict
	}
	c.JSON(code, gin.H{"error": err.Error()})
}

func (s *Server) pendingFiles(id string) ([]string, error) {
	changes, err := s.store.GetOperationChanges(id)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, row := range changes {
		if row.RevertedAt != nil {
			continue
		}
		switch row.ChangeType {
		case "file_move", "organize_rename", undo.ChangeTypeTagWrite, undo.ChangeTypeBookFileMove, undo.ChangeTypeFileCopy:
			ids = append(ids, row.ID)
		}
	}
	return ids, nil
}

type laterRun struct {
	ID      tasks.RunID `json:"id"`
	Kind    tasks.Kind  `json:"kind"`
	Started time.Time   `json:"started_at"`
}

// Journal stamps also catch overlapping writers and clock skew. For writers
// without per-item journals use the start/finish window and point checkpoint.
func (s *Server) laterRuns(ctx context.Context, id string, p backup.PointPreview) ([]laterRun, error) {
	out := []laterRun{}
	q := tasks.RunQuery{RunFilter: tasks.RunFilter{Limit: 1000}}
	for {
		n := 0
		for rec, err := range s.taskRows().List(ctx, q) {
			if err != nil {
				return nil, err
			}
			n++
			q.After = rec.ID
			if string(rec.ID) == id || !corerun.PlainID(string(rec.ID)) {
				continue
			}
			changes, err := s.store.GetOperationChanges(string(rec.ID))
			if err != nil {
				return nil, err
			}
			started := rec.Started
			if started.IsZero() {
				started = rec.Created
			}
			var res pointResult
			_ = json.Unmarshal(rec.Result, &res)
			later := len(changes) == 0 && res.Point != "" && (!started.Before(p.TakenAt) || rec.Finished.After(p.TakenAt))
			for _, row := range changes {
				if row.CreatedSeq > 0 && p.CurrentSeq > 0 {
					later = uint64(row.CreatedSeq) > p.JournalSeq && uint64(row.CreatedSeq) <= p.CurrentSeq
				} else {
					later = !row.CreatedAt.Before(p.TakenAt) || row.CreatedAt.IsZero() && !started.Before(p.TakenAt)
				}
				if later {
					break
				}
			}
			if later {
				// Only name operations the preview caller may see.
				if _, err := s.taskClient().Get(ctx, rec.ID); err != nil {
					continue
				}
				out = append(out, laterRun{rec.ID, rec.Kind, started})
			}
		}
		if n < q.Limit {
			return out, nil
		}
	}
}

func (s *Server) restorePreview(c *gin.Context) {
	p, ok := s.restoreTarget(c)
	if !ok {
		return
	}
	id := c.Param("id")
	files, err := s.pendingFiles(id)
	if err != nil {
		restoreError(c, err)
		return
	}
	later, err := s.laterRuns(c.Request.Context(), id, p)
	if err != nil {
		restoreError(c, err)
		return
	}
	c.JSON(200, gin.H{"point": p.Name, "taken_at": p.TakenAt, "journal_seq": p.JournalSeq, "current_seq": p.CurrentSeq, "other_runs": later, "has_file_changes": len(files) > 0})
}

// Registered only behind the authenticated admin, credential and owner gates.
func (s *Server) restoreOperation(c *gin.Context) {
	id := c.Param("id")
	var req struct {
		Confirm string `json:"confirm"`
	}
	if c.ShouldBindJSON(&req) != nil || req.Confirm != id || id == "" {
		c.JSON(400, gin.H{"error": "confirm must match the run id"})
		return
	}
	if !s.restoreMu.TryLock() {
		c.JSON(409, gin.H{"error": "restore in progress"})
		return
	}
	defer s.restoreMu.Unlock()
	if s.restorePending {
		c.JSON(409, gin.H{"error": "restore pending"})
		return
	}
	if s.restoreRestart == nil {
		c.JSON(503, gin.H{"error": "restart unavailable"})
		return
	}
	p, ok := s.restoreTarget(c)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	files, err := s.pendingFiles(id)
	if err != nil {
		restoreError(c, err)
		return
	}
	if len(files) > 0 {
		runner := s.operationsRevertRunner()
		if runner == nil {
			c.JSON(503, gin.H{"error": "file revert unavailable"})
			return
		}
		run, err := runner.RevertOperation(ctx, id)
		if err != nil {
			restoreError(c, err)
			return
		}
		remaining, err := s.pendingFiles(id)
		if err != nil {
			restoreError(c, err)
			return
		}
		if run.Pending || run.Blocked != "" || run.Refusal != "" || run.Failed || run.Result == nil || run.Result.Failed > 0 || len(remaining) > 0 {
			c.JSON(409, gin.H{"error": "file revert incomplete", "failures": remaining, "blocked": run.Blocked, "pending": run.Pending, "run_id": run.RunID})
			return
		}
	}
	ctx, err = restoreProof(ctx)
	if err != nil {
		httpapi.WriteError(c.Writer, c.Request, err, nil)
		return
	}
	if _, err := s.restorePoints.StageRestoreFromPoint(ctx, p.Name, backup.RestoreOptions{}); err != nil {
		restoreError(c, err)
		return
	}
	s.restorePending = true
	c.JSON(202, gin.H{"point": p.Name, "restarting": true})
	s.restoreRestart("restore from operation " + id)
}
