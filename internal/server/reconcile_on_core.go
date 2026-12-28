// file: internal/server/reconcile_on_core.go
// guid: a5f341d4-8fce-4762-bf78-3dbd808930ad

package server

import (
	"context"
	"time"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/books/kindrename"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers/corerun"
)

// reconcileScanKind is reconcile.scan's native kind, read from the rename map
// rather than spelled here: reconcileScanNative is its one declaration
// (books TestScheduleFor_KindListMatchesConversions).
var reconcileScanKind = func() tasks.Kind {
	t, _ := kindrename.Lookup(reconcileScanDefIDV2)
	return t.Kind
}()

// reconcileCoreListTimeout bounds one read of core's reconcile scan runs.
const reconcileCoreListTimeout = 5 * time.Second

// reconcileScans is every reconcile scan GET /operations/reconcile/scan/latest
// and the reconcile.missing-files fixer choose from, newest first: core's runs
// of books.reconcile.scan (the nightly one and the button's). A failed read logs
// and answers none.
func (s *Server) reconcileScans(limit int) []*database.Operation {
	if s.taskRows == nil {
		return nil
	}
	rows := s.taskRows()
	if rows == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), reconcileCoreListTimeout)
	defer cancel()
	var out []*database.Operation
	for rec, err := range rows.List(ctx, tasks.RunQuery{
		Kinds:     []tasks.Kind{reconcileScanKind},
		RunFilter: tasks.RunFilter{Limit: limit},
	}) {
		if err != nil {
			coreRunsLog.Warn("reconcile: reading core scan runs failed: %s", logger.SanitizeLogValue(err.Error()))
			return nil
		}
		out = append(out, reconcileRunAsOperation(rec, reconcileScanLegacyType))
	}
	sortOperationsNewestFirst(out)
	return out
}

// reconcileRunAsOperation is a core run as the v1 Operation shape the reconcile
// routes answer with: coreRunAsOperation plus the run's result as result_data
// and its error text as error_message.
func reconcileRunAsOperation(rec tasks.RunRecord, legacyType string) *database.Operation {
	op := coreRunAsOperation(rec.RunView, legacyType)
	if len(rec.Result) > 0 {
		r := string(rec.Result)
		op.ResultData = &r
	}
	if rec.Error != "" {
		e := rec.Error
		op.ErrorMessage = &e
	}
	return op
}

// coreRunAsOperation is a core run's view as a v1 Operation of type typ: the
// HEAD status word (corerun.Status), progress, the current item as the message
// and the run's times.
func coreRunAsOperation(v tasks.RunView, typ string) *database.Operation {
	op := &database.Operation{
		ID:        string(v.ID),
		UserID:    v.Actor.UserID,
		Type:      typ,
		Status:    corerun.Status(v.State),
		Progress:  v.Done,
		Total:     v.Total,
		Message:   v.Current,
		CreatedAt: v.Created,
	}
	if !v.Started.IsZero() {
		t := v.Started
		op.StartedAt = &t
	}
	if !v.Finished.IsZero() {
		t := v.Finished
		op.CompletedAt = &t
	}
	return op
}
