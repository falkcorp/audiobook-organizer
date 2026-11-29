// file: internal/maintenance/jobs/result_guard.go
// version: 0.1.0
// guid: b17e5c92-4d08-4a63-9f1b-2e6a8d03c7f5
// last-edited: 2026-11-28

package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/maintenance"
)

// A run's Result and its Error text are the two variable-size fields of ONE run
// record, and core commits that record in one storage batch that it refuses
// above core.storage.max_batch_bytes (256 MiB by default:
// core/storage/boot.go:144, core/storage/batch.go:538). What core does when the
// terminal commit is refused is log "attempt end not committed; the resume
// sweep decides at next boot" (core/internal/executor/attempt.go, finish) and
// leave the run un-terminated: nothing tells the operator why, and the Result
// is gone. A job whose Result lists some items in full (a failure, a protected
// file: cappedItems' priority statuses) has no size bound of its own, so it
// checks the size BEFORE it saves and fails the run itself, with a message that
// names the cause.

// resultMaxBytes is the most a job's Result may encode to, counted together
// with the encoded Error text the same run returns: core's default batch limit
// less 8 MiB. The 8 MiB is what else the terminal batch holds: the record's own
// fields, the run's event, the index keys, and the terminal notification, which
// core caps at 1 MiB (core/outbox/outbox.go:97 MaxPayloadBytes) and which never
// carries the Result or the Error (core/tasks/topics.go NewRunPayload). The
// Error text is counted because a job such as backfill-merge-undo-pointers joins
// every failure into it, so a run with many failures puts them in the record
// twice. This package cannot read the configured core.storage.max_batch_bytes
// (core exports no accessor, and reaching it would need a core change), so an
// operator who lowered it below this is NOT guarded here: the F5-18 F2a
// follow-up hand-back carries that. A run at the limit holds its items, the
// encoded Result (twice: saveResult sizes it and the executor encodes it again)
// and the Error text in memory at once, about 1 GiB.
const resultMaxBytes = 248 << 20

// ErrResultTooLarge is the failure of a run whose Result, with its Error text,
// would not fit one run record. The Result was not saved.
var ErrResultTooLarge = errors.New("maintenance: the run's Result is too large for one run record and was not saved")

// resultGuard is how a job guards its Result.
type resultGuard struct {
	// job names the job in the error.
	job string
	// limit overrides resultMaxBytes (zero uses it). A job carries it as an
	// unexported field that only a test sets, so the at-limit path can be
	// driven without a 248 MiB allocation and without a hook in core.
	limit int
	// fullList says where the items the Result lists in full live OUTSIDE it,
	// or says plainly that nowhere else holds them. It is quoted verbatim in
	// the error, so it must be true.
	fullList string
	// log receives the too-large error at Error level, whatever the run's
	// outcome. A cancelled run needs it: core ends a canceled run with no Error
	// text (core/internal/executor/attempt.go, the canceled arm of finish), so
	// without this line the cancelled run would keep neither a Result nor a
	// reason. nil logs nothing (a test's literal guard).
	log logger.LevelLogger
}

func (g resultGuard) max() int {
	if g.limit > 0 {
		return g.limit
	}
	return resultMaxBytes
}

// saveResult saves res through maintenance.SetResult, unless the record it
// would sit in is too large: then it saves nothing and returns ErrResultTooLarge
// with a short message (the counts, the limit, where the full list is). The
// run's own error runErr is dropped from that return, because for a job that
// joins every failure into it the text is what makes the record too large; only
// a context error is kept (errors.Is(err, context.Canceled) still holds on a
// cancelled run), since it is small and the executor's cancel handling reads it.
//
// Otherwise it returns runErr, joined with SetResult's own error if that fails.
func saveResult[T any](ctx context.Context, g resultGuard, res any, detail *cappedItems[T], runErr error) error {
	size, over := 0, detail.overflowed
	if !over {
		raw, err := json.Marshal(res)
		if err != nil {
			return errors.Join(runErr, fmt.Errorf("%s: encode result: %w", g.job, err))
		}
		size = len(raw)
		if runErr != nil {
			// The Error is stored as a JSON string in the same record, so its
			// encoded length is what counts (quotes and control characters
			// grow).
			enc, _ := json.Marshal(runErr.Error())
			size += len(enc)
		}
		over = size > g.max()
	}
	if over {
		err := tooLarge(g, detail, size, runErr)
		if g.log != nil {
			g.log.Error("%s", logger.SanitizeLogValue(err.Error()))
		}
		return err
	}
	if err := maintenance.SetResult(ctx, res); err != nil {
		return errors.Join(runErr, err)
	}
	return runErr
}

// tooLarge builds the named failure. size is 0 when the items were refused
// while collecting (the Result was never built).
func tooLarge[T any](g resultGuard, detail *cappedItems[T], size int, runErr error) error {
	var sb strings.Builder
	for i, s := range detail.order {
		if i > 0 {
			sb.WriteString(", ")
		}
		fmt.Fprintf(&sb, "%s=%d", s, detail.totals[s])
	}
	measured := "more than the limit"
	if size > 0 {
		measured = fmt.Sprintf("%d bytes", size)
	}
	err := fmt.Errorf("%w: %s: the Result with its error text is %s, over the limit of %d bytes "+
		"(core refuses a run record above core.storage.max_batch_bytes, 256 MiB by default); "+
		"no Result was saved and the run fails here instead of dropping items from it. "+
		"Totals: %s. The full list is not in this run record. Where it is: %s",
		ErrResultTooLarge, g.job, measured, g.max(), sb.String(), g.fullList)
	for _, ce := range []error{context.Canceled, context.DeadlineExceeded} {
		if errors.Is(runErr, ce) {
			return errors.Join(ce, err)
		}
	}
	return err
}
