// file: internal/plugins/maintenance/user_merge_head_test.go
// version: 1.0.0
// guid: a66974ac-2d56-4912-91a7-0ba808db82a4
// last-edited: 2026-12-07

// maintenance.user-merge runs the admin "merge user B into user A" tool
// (internal/usermerge) as a background operation: the apply, the resume of an
// interrupted apply, and the undo from a journal.
//
// It is PREVIEW BY DEFAULT: `{}` and `{"dry_run":true}` write nothing.
//
// A live run is refused unless it redeems a usermerge.Grant. The dedicated
// routes (POST /api/v1/users/:id/merge-into/:target/apply and
// /users/merges/:jid/{resume,undo}) mint the grant after their own checks (the
// credential-route guard, the owner gate, an active admin, actor is not the
// absorbed account) and enqueue this op with the grant token. The generic
// POST /api/v1/operations/v2 enqueues any registered definition with any
// params and none of those checks, so without the grant it would be a way
// around them; with it, an op enqueued there carries no valid token and writes
// nothing. The grant is bound to the actor recorded on the op row, so a token
// copied out of GET /operations into an op of another user's is refused too.
package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/usermerge"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) userMergeDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:      UserMergeOpID,
		Preview: sdk.PreviewSpec{Params: userMergeParams{}},
		// LivenessNone plus ProgressTimeout: the merge holds process-local locks
		// (the merge serialization lock and per-book stripes), so the watchdog
		// must not reap it while it runs, and it never runs isolated.
		Liveness:        sdk.LivenessNone,
		ProgressTimeout: 30 * time.Minute,
		Plugin:          "maintenance",
		DisplayName:     "Merge one user into another",
		Description:     userMergeHelp,
		// A resumed run would merge without the click that started it; an
		// interrupted merge is resumed from the Users page.
		ResumePolicy:    sdk.ResumeDrop,
		DefaultPriority: sdk.PriorityHigh,
		ConcurrencyKey:  UserMergeOpID,
		Cancellable:     true,
		Isolate:         false,
		Timeout:         2 * time.Hour,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runUserMerge,
	}
}

// userMergeHeadWriter is HEAD's writer: the user-merge service itself.
type userMergeHeadWriter struct{ svc *usermerge.Service }

func (w userMergeHeadWriter) ApplyUserMerge(ctx context.Context, req usermerge.ApplyRequest, prog usermerge.Progress) (*usermerge.Journal, error) {
	return w.svc.Apply(ctx, req, prog)
}

func (w userMergeHeadWriter) ResumeUserMerge(ctx context.Context, id string, prog usermerge.Progress) (*usermerge.Journal, error) {
	return w.svc.Resume(ctx, id, prog)
}

func (w userMergeHeadWriter) UndoUserMerge(ctx context.Context, req usermerge.UndoRequest, prog usermerge.Progress) (*usermerge.Journal, error) {
	return w.svc.Undo(ctx, req, prog)
}

func (p *Plugin) runUserMerge(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
	var params userMergeParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return fmt.Errorf("parse params: %w", err)
		}
	}
	svc := p.deps.UserMerge()
	if svc == nil {
		return errors.New("user-merge: this store cannot merge users")
	}
	opID := opsregistry.ReporterOpID(reporter)
	env := userMergeEnv{
		Store:  svc,
		Writer: userMergeHeadWriter{svc: svc},
		Grants: usermerge.DefaultGrants,
		Actor: func() (string, bool, error) {
			reader, ok := p.deps.OperationQueueStore().(interface {
				GetOperationV2(id string) (*database.OperationV2Row, error)
			})
			if !ok || opID == "" {
				return "", false, errors.New("operation store cannot read this run's row")
			}
			row, err := reader.GetOperationV2(opID)
			if err != nil || row == nil || row.ActorUserID == nil {
				return "", false, err
			}
			return *row.ActorUserID, row.ManualRetryCount == 0 && row.ResumeCount == 0, nil
		},
		SetResult: func(v any) error { return opsregistry.ReporterSetResult(reporter, v) },
		Progress: func(done, total int, msg string) {
			_ = reporter.UpdateProgress(done, total, msg)
			opsregistry.TouchLiveness(reporter)
		},
		Log: func(level slog.Level, msg string) { _ = reporter.Log(level, msg) },
	}
	return runUserMerge(ctx, params, env)
}

// runUserMerge is HEAD's entry: the mode comes from the params' dry-run switch.
func runUserMerge(ctx context.Context, params userMergeParams, env userMergeEnv) error {
	dry, err := opmode.ResolveDryRun(UserMergeOpID, params.DryRun, params.DryRunCamel)
	if err != nil {
		return err
	}
	return userMergeCore(ctx, dry, params, env)
}
