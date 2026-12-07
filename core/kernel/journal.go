// file: core/kernel/journal.go
// version: 1.0.0
// guid: 7d2f4b91-3c6e-4a85-b0e7-5f19c8a2d463
// last-edited: 2026-12-07

package kernel

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/falkcorp/mediacore/httpapi"
	"github.com/falkcorp/mediacore/internal/loghttp"
	"github.com/falkcorp/mediacore/internal/logjournal"
	"github.com/falkcorp/mediacore/log"
)

// kernelJournal is the system-log journal (05-logging §5) as the kernel runs
// it with the tasks switch on (F5-18 steps 5 and 8): one Store over core's
// c/log/ keyspace, shared by the tap that writes it, the prune kind and the
// query route, so the store's per-millisecond ULID high-water mark is one.
type kernelJournal struct {
	store *logjournal.Store
	tap   atomic.Pointer[logjournal.Tap] // nil until startJournalTap, and again after stopJournalTap
}

// journalCounters is the source of the log bridge's two journal families: the
// running tap's counters, zero when none runs.
func (k *Kernel) journalCounters() logjournal.TapCounters {
	if k.journal == nil {
		return logjournal.TapCounters{}
	}
	if t := k.journal.tap.Load(); t != nil {
		return t.Counters()
	}
	return logjournal.TapCounters{}
}

// otherUserPredicate is the enabled modules' LogOtherUserData predicates
// combined: a record is another user's data when any module says so. nil when
// no module registered one.
func (k *Kernel) otherUserPredicate() log.OtherUserPredicate {
	var preds []log.OtherUserPredicate
	for _, e := range k.entries {
		if e.enabled && e.rec.OtherUserData != nil {
			preds = append(preds, e.rec.OtherUserData)
		}
	}
	switch len(preds) {
	case 0:
		return nil
	case 1:
		return preds[0]
	}
	return func(rec log.Record, viewer string) bool {
		for _, p := range preds {
			if p(rec, viewer) {
				return true
			}
		}
		return false
	}
}

// mountLogRoutes mounts loghttp (GET /api/core/v1/system/logs) on the core
// group: the system-log view's route once HEAD's /api/v1/system/logs is gone
// (F5-18 step 5).
func (k *Kernel) mountLogRoutes(g *httpapi.Group) error {
	if k.journal == nil {
		return fmt.Errorf("kernel: log routes: no journal store")
	}
	if err := loghttp.Register(g, loghttp.Deps{Journal: k.journal.store, OtherUser: k.otherUserPredicate()}); err != nil {
		return fmt.Errorf("kernel: log routes: %w", err)
	}
	return nil
}

// describeLogRoutes is Describe's counterpart of mountLogRoutes: the route over
// an empty journal, so the OpenAPI document carries it.
func describeLogRoutes(g *httpapi.Group) error {
	if err := loghttp.Register(g, loghttp.Deps{Journal: inertJournal{}}); err != nil {
		return fmt.Errorf("kernel: describe: log routes: %w", err)
	}
	return nil
}

// inertJournal is the JournalStore of a described router: it serves nothing.
type inertJournal struct{}

func (inertJournal) Append(context.Context, []log.Record) error { return nil }
func (inertJournal) Query(context.Context, log.JournalQuery) (log.JournalPage, error) {
	return log.JournalPage{}, nil
}
func (inertJournal) Prune(context.Context, time.Time, int) (int, bool, error) { return 0, false, nil }

// startJournalTap starts the journal tap (05-logging §4 step 2: after storage
// and tasks are up; a record logged before is not journaled). With
// core.log.journal.enabled off the tap is inert. A boot with no log pipeline
// of its own (Config.Logger) has nothing to tap.
func (k *Kernel) startJournalTap() error {
	if k.journal == nil || k.logging == nil || k.journal.tap.Load() != nil {
		return nil
	}
	cfg, err := k.coreConfig()
	if err != nil {
		return err
	}
	t, err := logjournal.StartTap(k.logging, k.journal.store, *cfg.journal.Get())
	if err != nil {
		return fmt.Errorf("kernel: journal tap: %w", err)
	}
	k.journal.tap.Store(t)
	return nil
}

// stopJournalTap takes the tap off the pipeline and writes what its batcher
// holds, while storage is still open: closeCore calls it before the store
// closes, since the logger's own Close runs after (records logged after this
// go to the primary output only).
func (k *Kernel) stopJournalTap(ctx context.Context) error {
	if k.journal == nil {
		return nil
	}
	t := k.journal.tap.Swap(nil)
	if t == nil {
		return nil
	}
	if err := t.Stop(ctx); err != nil {
		return fmt.Errorf("kernel: journal tap: last write: %w", err)
	}
	return nil
}
