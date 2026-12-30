// file: internal/server/operation_restore.go
// guid: 721d6281-92ec-4c79-8910-a247c5fd5aa1

package server

import (
	"strings"

	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	"github.com/falkcorp/audiobook-organizer/internal/books/flipshape"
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
	var service backup.RestorePoints
	if r.points != nil {
		service = r.points()
	}
	if service != nil && result.Point == result.Offer.Point {
		points, err := service.List(ctx)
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
// parents: each batch enqueues the next, so a long queue is a long chain. It
// only stops a loop: a scan of the whole library is thousands of batches.
const maxPointChain = 100_000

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
	case errors.Is(err, storage.ErrSwapPending), errors.Is(err, backup.ErrBackupInProgress), errors.Is(err, backup.ErrBackupTooNew):
		code = http.StatusConflict
	}
	c.JSON(code, gin.H{"error": err.Error()})
}

type laterRun struct {
	ID      tasks.RunID `json:"id"`
	Kind    tasks.Kind  `json:"kind"`
	Started time.Time   `json:"started_at"`
}

// laterRuns lists the other runs that wrote after the point, whose work the
// restore also undoes: the ones with a journal row stamped after it, and, for
// writers without per-item journals, the ones that took a point of their own
// or this one and were running since. The stamps are the journal clock's, in
// wall-clock nanoseconds, so they compare with the time the point was taken.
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
			if !rec.Finished.IsZero() && rec.Finished.Before(p.TakenAt) {
				continue // it ended before the point was taken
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
			later := len(changes) == 0 && res.Point != ""
			for _, row := range changes {
				if later = undo.CreatedKey(row) > p.TakenAt.UnixNano(); later {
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
	ctx := c.Request.Context()
	later, err := s.laterRuns(ctx, c.Param("id"), p)
	if err != nil {
		restoreError(c, err)
		return
	}
	plan, err := s.restorePlan(ctx, p.Name)
	if err != nil {
		restoreError(c, err)
		return
	}
	c.JSON(200, gin.H{
		"point": p.Name, "taken_at": p.TakenAt, "other_runs": later,
		"has_file_changes": len(plan.Moves) > 0,
		"files_to_move":    len(plan.Moves), "copies_left": plan.CopiesLeft,
		"files_missing": len(plan.Missing), "missing_paths": missingPaths(plan),
	})
}

// missingPaths is a sample of the files a restore cannot find.
func missingPaths(plan audiobooks.RestorePlan) []string {
	out := []string{}
	for _, c := range plan.Missing[:min(len(plan.Missing), 20)] {
		out = append(out, c.Old)
	}
	return out
}

// restoreAnswer is how the restore ended: the route's status and body.
type restoreAnswer struct {
	code int
	body gin.H
}

// restoreOperation puts the files back, stages the database and restarts.
// The work is a run of books.operations.revert, which runs beside no other
// writer; a run that outlasts revertRunWait is answered 202 with pending and
// goes on. Registered only behind the authenticated admin, credential and
// owner gates.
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
	waiting := false // the lock passes to the goroutine that waits for the run
	defer func() {
		if !waiting {
			s.restoreMu.Unlock()
		}
	}()
	if s.restorePending.Load() {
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
	proof, err := restoreProof(c.Request.Context())
	if err != nil {
		httpapi.WriteError(c.Writer, c.Request, err, nil)
		return
	}
	// The run outlives the request, and carries the proof this request was
	// judged by: its parameters could not, and a run anyone else starts finds
	// no grant.
	proof = context.WithoutCancel(proof)
	s.restoreGrant.Store(&restoreGrant{point: p.Name, ctx: proof})
	runner := coreRevertRunner{client: s.taskClient, rows: s.taskRows}
	run, err := runner.start(c.Request.Context(), operationRevertParams{OperationID: id, RestorePoint: p.Name})
	if err != nil {
		s.restoreGrant.Store(nil)
		restoreError(c, err)
		return
	}
	waiting = true
	done, gone := make(chan restoreAnswer), make(chan struct{})
	restart := func() { s.restoreRestart("restore from operation " + id) }
	go func() {
		defer s.restoreMu.Unlock()
		a := s.awaitRestore(proof, runner, run, p.Name)
		select {
		case done <- a:
		case <-gone:
			if a.code == http.StatusAccepted {
				restart()
			}
		}
	}()
	select {
	case a := <-done:
		c.JSON(a.code, a.body)
		if a.code == http.StatusAccepted {
			restart()
		}
	case <-time.After(revertRunWait):
		close(gone)
		c.JSON(202, gin.H{"point": p.Name, "restarting": false, "pending": true, "run_id": run})
	}
}

// maxAwaitRetries bounds how often awaitRestore reads again after an error.
const maxAwaitRetries = 600

// awaitRestore waits for the restore's run to end, however long it takes.
func (s *Server) awaitRestore(ctx context.Context, runner coreRevertRunner, run tasks.RunID, point string) restoreAnswer {
	defer s.restoreGrant.Store(nil)
	client := s.taskClient()
	out, err := runner.await(ctx, client, run)
	// A failed read is retried: the run goes on without its watcher, and once
	// it has staged the database nothing but this restarts the server.
	for retries := 0; !s.restorePending.Load() && (out.Pending || err != nil && retries < maxAwaitRetries); {
		if err != nil {
			retries++
			time.Sleep(revertRunPoll)
		}
		out, err = runner.await(ctx, client, run)
	}
	if s.restorePending.Load() {
		// Staged: whatever became of the run's record, the restart is due.
		return restoreAnswer{202, gin.H{"point": point, "restarting": true}}
	}
	msg := out.Message
	switch {
	case err != nil:
		msg = err.Error()
	case out.Blocked != "":
		msg = "another job is writing to the library"
	case msg == "":
		msg = "the restore did not finish"
	}
	return restoreAnswer{409, gin.H{"error": msg, "blocked": out.Blocked, "run_id": run}}
}

// restoreGrant is the owner proof of the one restore under way.
type restoreGrant struct {
	point string
	ctx   context.Context
}

// restoreFilesResult is what a restore did to the files.
type restoreFilesResult struct {
	Moved      int                            `json:"files_moved"`
	CopiesLeft int                            `json:"copies_left"`
	Missing    int                            `json:"files_missing"`
	Sample     []string                       `json:"missing_paths,omitempty"`
	Tags       int                            `json:"tags_restored"`
	TagsFailed int                            `json:"tags_failed"`
	TagErrors  []audiobooks.RestoreTagFailure `json:"tag_errors,omitempty"`
}

// pathComparer is the store's comparison with an earlier copy of itself.
type pathComparer interface {
	PathsChangedSince(context.Context, storage.LegacyRange) ([]database.ChangedPath, error)
}

func (s *Server) restorePlan(ctx context.Context, point string) (audiobooks.RestorePlan, error) {
	store, ok := database.AsCapability[pathComparer](s.storeForWiring())
	if !ok {
		return audiobooks.RestorePlan{}, errors.New("this store cannot be compared with a restore point")
	}
	var changes []database.ChangedPath
	err := s.restorePoints.ReadPoint(ctx, point, flipshape.BooksOwner, func(old storage.LegacyRange) (err error) {
		changes, err = store.PathsChangedSince(ctx, old)
		return err
	})
	if err != nil {
		return audiobooks.RestorePlan{}, fmt.Errorf("compare with the restore point: %w", err)
	}
	return audiobooks.PlanRestoreFiles(ctx, changes)
}

// tagWritesSince are the journaled tag writes after the point, any run's.
func (s *Server) tagWritesSince(ctx context.Context, since time.Time) ([]*database.OperationChange, error) {
	store, ok := database.AsCapability[interface {
		ScanOperationChanges(func(*database.OperationChange) error) error
	}](s.storeForWiring())
	if !ok {
		return nil, errors.New("this store's journal cannot be read")
	}
	var rows []*database.OperationChange
	err := store.ScanOperationChanges(func(row *database.OperationChange) error {
		if row.ChangeType == undo.ChangeTypeTagWrite && row.RevertedAt == nil && undo.CreatedKey(row) > since.UnixNano() {
			rows = append(rows, row)
		}
		return ctx.Err()
	})
	return rows, err
}

// restoreToPoint is the restore's run: tags back, files back, database staged.
// The restored database describes the files as they were at the point, so the
// files go first, and go forward again when the database cannot follow.
func (s *Server) restoreToPoint(ctx context.Context, point string) (*restoreFilesResult, error) {
	grant := s.restoreGrant.Load()
	if grant == nil || grant.point != point {
		return nil, errors.New("a restore starts only from its confirmation in the app")
	}
	p, err := s.restorePoints.PreviewRestoreFromPoint(ctx, point)
	if err != nil {
		return nil, err
	}
	plan, err := s.restorePlan(ctx, point)
	if err != nil {
		return nil, err
	}
	out := &restoreFilesResult{Moved: len(plan.Moves), CopiesLeft: plan.CopiesLeft, Missing: len(plan.Missing), Sample: missingPaths(plan)}
	rows, err := s.tagWritesSince(ctx, p.TakenAt)
	if err != nil {
		return nil, err
	}
	var failed []audiobooks.RestoreTagFailure
	if out.Tags, failed, err = audiobooks.NewRevertService(s.storeForWiring()).RestoreFileTags(ctx, rows); err != nil {
		return nil, err
	}
	out.TagsFailed, out.TagErrors = len(failed), failed[:min(len(failed), 20)]
	undoMoves, err := plan.Run(ctx)
	if err != nil {
		return nil, fmt.Errorf("the files could not be put back, so nothing was restored: %w", err)
	}
	if _, err := s.restorePoints.StageRestoreFromPoint(grant.ctx, point, backup.RestoreOptions{}); err != nil {
		return nil, errors.Join(fmt.Errorf("the database could not be restored: %w", err), undoMoves())
	}
	s.restorePending.Store(true)
	return out, nil
}
