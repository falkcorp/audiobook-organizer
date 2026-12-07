// file: internal/server/reconcile_on_core.go
// version: 1.0.0
// guid: a5f341d4-8fce-4762-bf78-3dbd808930ad
// last-edited: 2026-12-07

package server

import (
	"context"
	"log/slog"
	"time"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/books/cutover/kindrename"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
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
// and the reconcile.missing-files fixer choose from, newest first. Under the
// tasks flip the scans are core runs of books.reconcile.scan (the nightly one
// and the button's), which HEAD's v2 operation store never sees, so they are
// read from core's run store and merged with the v2 rows the store still holds
// from before the flip: a library whose last good scan predates the flip keeps
// showing it until a core scan completes. A failed core read logs and leaves
// the v2 rows, as a failed v2 read leaves none.
func (s *Server) reconcileScans(store reconcileOpLister, limit int) []*database.Operation {
	ops := recentReconcileScans(store, limit, s.canonicalDefIDFunc())
	if s.tasksOnCore == nil || s.taskRows == nil {
		return ops
	}
	rows := s.taskRows()
	if rows == nil {
		return ops
	}
	ctx, cancel := context.WithTimeout(context.Background(), reconcileCoreListTimeout)
	defer cancel()
	var core []*database.Operation
	for rec, err := range rows.List(ctx, tasks.RunQuery{
		Kinds:     []tasks.Kind{reconcileScanKind},
		RunFilter: tasks.RunFilter{Limit: limit},
	}) {
		if err != nil {
			slog.Warn("reconcile: reading core scan runs failed", "error", err)
			core = nil
			break
		}
		core = append(core, reconcileRunAsOperation(rec, reconcileScanLegacyType))
	}
	return mergeReconcileScans(ops, core, limit)
}

// mergeReconcileScans joins two newest-first lists into one, newest first,
// dropping a repeated id and keeping at most limit.
func mergeReconcileScans(a, b []*database.Operation, limit int) []*database.Operation {
	out := make([]*database.Operation, 0, len(a)+len(b))
	seen := make(map[string]bool, len(a)+len(b))
	for _, l := range [][]*database.Operation{a, b} {
		for _, op := range l {
			if op == nil || seen[op.ID] {
				continue
			}
			seen[op.ID] = true
			out = append(out, op)
		}
	}
	sortOperationsNewestFirst(out)
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// reconcileRunAsOperation is a core run as the v1 Operation shape the reconcile
// routes answer with: the HEAD status word (corerun.Status), the run's result
// as result_data and its error text as error_message.
func reconcileRunAsOperation(rec tasks.RunRecord, legacyType string) *database.Operation {
	op := &database.Operation{
		ID:        string(rec.ID),
		UserID:    rec.Actor.UserID,
		Type:      legacyType,
		Status:    corerun.Status(rec.State),
		Progress:  rec.Done,
		Total:     rec.Total,
		Message:   rec.Current,
		CreatedAt: rec.Created,
	}
	if !rec.Started.IsZero() {
		t := rec.Started
		op.StartedAt = &t
	}
	if !rec.Finished.IsZero() {
		t := rec.Finished
		op.CompletedAt = &t
	}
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
