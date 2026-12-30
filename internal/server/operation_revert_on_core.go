// file: internal/server/operation_revert_on_core.go
// guid: 6b129bf6-2f93-4425-aa70-5d29cd88436a

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskmanage"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers/operations"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
)

// operationRevertKind is the kind POST /operations/:id/revert runs under the
// tasks flip. HEAD ran a revert in the request under its registry's write-set
// gate (WithRevertWriteGate); the flip moved every writer onto core's
// executor, which that gate cannot see, so the revert became a core run whose
// Effects keep it and the writers apart (F5-18 step 4c).
//
// Its Effects are Writes(every books resource): a revert rewrites whatever its
// operation wrote, and core's Effects are a definition's, not a run's. That is
// coarser than HEAD's gate, which held only the reverted def's write-set: a
// revert now waits for any writer, and every writer waits for a revert. The
// F5-18 thread accepted that (2026-12-07); reverts are short.
// reasonRevertJournal: a revert rewrites whatever its operation journaled,
// across 48 change types, some keyed by series or author rather than book and
// some restoring books (merges, deletes) that no longer exist; its book set is
// not known before the revert reads it. It declares every books resource and
// runs beside no other writer.
const reasonRevertJournal = "revert's book set is the journal's, not known up front; runs alone"

const operationRevertKind tasks.Kind = "books.operations.revert"

// operationRevertOwnerRoute keeps the generic start route from starting a
// revert: POST /operations/:id/revert asks the caller to read the operation and
// to undo it (the undo/preflight gates) before it starts the run, and a
// definition cannot state those.
const operationRevertOwnerRoute = "started only by POST /operations/:id/revert, which checks the caller may read and undo that operation before the run exists"

// operationRevertParams are the kind's params.
type operationRevertParams struct {
	OperationID string `json:"operation_id"`
	// RestorePoint makes the run a restore of that point instead: the files go
	// back to where the point's database has them, and the database is staged.
	// Only POST /operations/:id/restore can start one that runs
	// (Server.restoreGrant).
	RestorePoint string `json:"restore_point,omitempty"`
}

// operationRevertResult is the run's Result: the revert's report, or the
// refusal it answered before changing anything (operations.RevertRefusal*).
type operationRevertResult struct {
	Result  *audiobooks.RevertResult `json:"result,omitempty"`
	Refusal string                   `json:"refusal,omitempty"`
	Message string                   `json:"message,omitempty"`
	Restore *restoreFilesResult      `json:"restore,omitempty"`
}

// operationRevertNative is the books.operations.revert definition. It runs live
// only: a revert has no preview (GET /operations/:id/undo/preflight is that).
// A run interrupted by a restart is not resumed: whatever rows it restored stay
// restored, and the operator reverts again, which skips them.
func (s *Server) operationRevertNative() tasks.Definition {
	c := tasks.Common{
		Title: "Revert an operation",
		Help: "Undoes the restorable changes an operation journaled. Started by POST /api/v1/operations/:id/revert; " +
			"it declares every books resource, so it never runs beside another writer.",
		Effects: t7Writes(bookres.All()...).WholeKind(reasonRevertJournal),
		Perms: tasks.Permissions{
			Start:          t7StartRequirement([]auth.Permission{auth.PermLibraryOrganize}),
			Manage:         taskmanage.Requirement(),
			OwnerRouteOnly: operationRevertOwnerRoute,
		},
		Resume:  tasks.ResumeDrop,
		Timeout: 30 * time.Minute,
	}
	return tasks.Task(operationRevertKind, tasks.TaskSpec[json.RawMessage, operationRevertResult]{
		Common: c,
		Run: func(rc *tasks.RC, raw json.RawMessage) (operationRevertResult, error) {
			if rc.Mode() != tasks.ModeLive {
				return operationRevertResult{}, fmt.Errorf("%s: a revert runs live only", operationRevertKind)
			}
			var p operationRevertParams
			if err := json.Unmarshal(raw, &p); err != nil || p.OperationID == "" {
				return operationRevertResult{}, fmt.Errorf("%s: params need operation_id", operationRevertKind)
			}
			if p.RestorePoint != "" {
				res, err := s.restoreToPoint(rc.Context(), p.RestorePoint)
				if err != nil {
					rc.ClosingSummary("Nothing was restored")
				}
				return operationRevertResult{Restore: res}, err
			}
			res, err := s.revertOperation(p.OperationID, s.revertActorOf(rc.Actor()))
			var notRestorable *audiobooks.NotRestorableError
			var retireBlocked *undo.RetireRevertBlockedError
			switch {
			case errors.As(err, &notRestorable):
				return operationRevertResult{Refusal: operations.RevertRefusalNotRestorable, Message: notRestorable.Error()}, err
			case errors.As(err, &retireBlocked):
				return operationRevertResult{Refusal: operations.RevertRefusalRetireBlocked, Message: retireBlocked.Error()}, err
			}
			return operationRevertResult{Result: res}, err
		},
	})
}

// revertActorOf is the revert's actor for the decision records it writes: the
// run's stamped user and their username from the account directory. A system
// actor, or a user the directory no longer lists, records no name.
func (s *Server) revertActorOf(a tasks.Actor) audiobooks.RevertActor {
	if a.UserID == "" {
		return audiobooks.RevertActor{}
	}
	out := audiobooks.RevertActor{UserID: a.UserID}
	if st := s.storeForWiring(); st != nil {
		if users, err := st.ListUsers(); err == nil {
			for _, u := range users {
				if u.ID == a.UserID {
					out.Name = u.Username
					break
				}
			}
		}
	}
	return out
}

// revertRunWait bounds how long the revert route waits for its run before it
// answers 202 with the run's ID; revertRunPoll is the read interval.
var (
	revertRunWait = 30 * time.Second
	revertRunPoll = 100 * time.Millisecond
)

// coreRevertRunner is the revert route's operations.RevertRunner under the
// tasks flip: it starts books.operations.revert as the request's caller and
// waits for its end.
type coreRevertRunner struct {
	client func() tasks.Client
	rows   func() TaskRows
}

// operationsRevertRunner is the runner under the tasks flip, nil without it.
func (s *Server) operationsRevertRunner() operations.RevertRunner {
	if s.taskClient == nil || s.taskRows == nil {
		return nil
	}
	return coreRevertRunner{client: s.taskClient, rows: s.taskRows}
}

func (r coreRevertRunner) RevertOperation(ctx context.Context, id string) (operations.RevertRun, error) {
	run, err := r.start(ctx, operationRevertParams{OperationID: id})
	if err != nil {
		return operations.RevertRun{}, err
	}
	return r.await(ctx, r.client(), run)
}

func (r coreRevertRunner) start(ctx context.Context, p operationRevertParams) (tasks.RunID, error) {
	c := r.client()
	if c == nil {
		return "", errors.New("no task client is bound")
	}
	params, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	ref, err := c.Start(ctx, operationRevertKind, tasks.StartRequest{Mode: tasks.ModeRequestLive, Params: params})
	return ref.ID, err
}

// await reads run id until it ends, is deferred behind a writer (canceled,
// Blocked names the writer) or outlasts revertRunWait (Pending). It is its own
// function so the start above is not behind its timer (arch
// TestGateSites_NoStartBehindATimer): the run is started once, then watched.
func (r coreRevertRunner) await(ctx context.Context, c tasks.Client, id tasks.RunID) (operations.RevertRun, error) {
	ref := tasks.RunRef{ID: id}
	out := operations.RevertRun{RunID: string(ref.ID)}
	deadline := time.Now().Add(revertRunWait)
	for {
		v, err := c.Get(ctx, ref.ID)
		if err != nil {
			return out, err
		}
		switch {
		case v.State.Terminal():
			return r.ended(ctx, out, v)
		case v.State == tasks.StateQueued && (v.Deferred == "writeset" || v.Deferred == "key"):
			// Behind a writer of the same tables, or another revert: HEAD's gate
			// refused at once, so this does too, and nothing ran.
			if err := c.Cancel(ctx, ref.ID); err != nil && !errors.Is(err, tasks.ErrRunNotFound) {
				return out, err
			}
			out.Blocked = blockerName(ctx, c, v)
			return out, nil
		}
		if time.Now().After(deadline) {
			out.Pending = true
			return out, nil
		}
		select {
		case <-ctx.Done():
			return out, ctx.Err()
		case <-time.After(revertRunPoll):
		}
	}
}

// blockerName names the run a revert was deferred behind: its kind when the
// caller may view it, else "another operation".
func blockerName(ctx context.Context, c tasks.Client, v tasks.RunView) string {
	if v.BlockedBy != "" {
		if b, err := c.Get(ctx, v.BlockedBy); err == nil {
			return fmt.Sprintf("%s (run %s)", b.Kind, b.ID)
		}
	}
	return "another operation"
}

// ended maps the run's end onto the route's answer: its stored Result, and
// whether it failed with its error text.
func (r coreRevertRunner) ended(ctx context.Context, out operations.RevertRun, v tasks.RunView) (operations.RevertRun, error) {
	out.Failed = v.State != tasks.StateSucceeded
	q := tasks.RunQuery{Kinds: []tasks.Kind{operationRevertKind}, RunFilter: tasks.RunFilter{Since: v.Created, Limit: 100}}
	for rec, err := range r.rows().List(ctx, q) {
		if err != nil {
			return out, err
		}
		if rec.ID != v.ID {
			continue
		}
		var res operationRevertResult
		if len(rec.Result) > 0 {
			if err := json.Unmarshal(rec.Result, &res); err != nil {
				return out, fmt.Errorf("revert run %s: decode its result: %w", v.ID, err)
			}
		}
		out.Result, out.Refusal = res.Result, res.Refusal
		out.Message = res.Message
		if out.Message == "" {
			out.Message = rec.Error
		}
		break
	}
	if out.Failed && out.Message == "" {
		out.Message = fmt.Sprintf("the revert run ended %s", v.State)
	}
	return out, nil
}
