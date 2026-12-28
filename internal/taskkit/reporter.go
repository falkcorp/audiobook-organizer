// file: internal/taskkit/reporter.go
// guid: 433861a8-a728-46c0-ac76-7dd2a5451c78

package taskkit

import (
	"context"
	"errors"
	"log/slog"
)

// Reporter is the per-run API surface for an in-flight operation.
type Reporter interface {
	UpdateProgress(current, total int, message string) error
	Log(level slog.Level, message string, attrs ...slog.Attr) error
	Logger() *slog.Logger
	Checkpoint(state any) error
	IsCanceled() bool
	RunPhase(ctx context.Context, name string, fn func(context.Context, Reporter) error) error
	Trigger(ctx context.Context, eventName string, payload any) error
	// SetCurrentItem sets the ephemeral "currently working on" label. It is
	// purely in-memory (no DB write) and fans out via SSE as op.current_item.
	// Pass an empty string to clear the label. Safe to call once per loop
	// iteration without measurable cost.
	SetCurrentItem(label string)
}

// OpID returns the operation id a Reporter belongs to, or "" if the
// reporter cannot say.
//
// Reporter does not carry the id, so a fake need not implement it. Callers must
// treat "" as "unknown", not as an error.
func OpID(rep Reporter) string {
	if r, ok := rep.(interface{ OpID() string }); ok {
		return r.OpID()
	}
	return ""
}

// LivenessToucher is implemented by reporters that can stamp an op's liveness
// clock without reporting progress.
//
// The watchdog stops a run that reports nothing within its ProgressTimeout, and
// RunItems owns the counts it reports: a loop inside one long item has no other
// way to say "still working". On 2026-09-13 maintenance.tag-backfill was killed as
// stuck while reading the 1,400+ files of one book, losing the whole dry-run
// result.
//
// Call TouchLiveness only after real work finished (a file read, a batch
// written) -- never from a timer. A heartbeat that fires regardless of progress
// would defeat the watchdog for exactly the ops it exists to catch.
type LivenessToucher interface {
	TouchLiveness()
}

// TouchLiveness stamps rep's liveness clock if it can, and does nothing if it
// cannot (test fakes, adapters). It writes nothing to the store and changes no
// progress numbers, so it is cheap enough to call once per file.
func TouchLiveness(rep Reporter) {
	if t, ok := rep.(LivenessToucher); ok {
		t.TouchLiveness()
	}
}

// NoOpAttrKey is the reporter.Log attribute that marks a line as reporting a
// run that found nothing to do. recordActivity turns it into activity.NoOpTag
// on the mirrored activity entry, which the activity feed hides by default, so
// an op enqueued at every boot that is usually a no-op (the one-time backfills
// startBackfills enqueues) does not add a visible line per restart. Pass it as
// NoOpAttr().
const NoOpAttrKey = "no_op"

// NoOpAttr returns the NoOpAttrKey attribute for reporter.Log.
func NoOpAttr() slog.Attr { return slog.Bool(NoOpAttrKey, true) }

// ErrScanStandDownLost reports that a holder's lease lapsed (no heartbeat inside
// the lease window) so the scanner may already be running again. The holder's
// context is canceled with this cause and its remaining writes are abandoned.
var ErrScanStandDownLost = errors.New("scan stand-down lease lost; remaining metadata writes abandoned")
