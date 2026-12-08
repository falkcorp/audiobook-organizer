// file: internal/repairs/rcreporter.go
// version: 1.0.1
// guid: c5cf37f0-6079-49e8-b167-39fb7cbaf6d9
// last-edited: 2026-12-07

package repairs

import (
	"context"
	"log/slog"

	"github.com/falkcorp/mediacore/tasks"
)

// rcReporter is the Reporter that Fixer.Plan and Fixer.Replan take over a
// native run: progress and the log go to the run. Over an item (Replan runs
// inside one) there is no run-level progress to write, so it is ignored:
// Replan reports nothing but log lines.
type rcReporter struct {
	ctx      context.Context
	log      *slog.Logger
	progress func(done, total int64, known bool)
	note     func(string)
	touch    func()
}

var _ Reporter = (*rcReporter)(nil)

// newRCReporter is the reporter of a run's own body (a plan's Candidates).
func newRCReporter(rc *tasks.RC) *rcReporter {
	p := rc.Progress()
	return &rcReporter{
		ctx: rc.Context(),
		log: rc.Log(),
		progress: func(done, total int64, known bool) {
			if known {
				p.Set(done, tasks.Known(total))
			} else {
				p.Set(done, tasks.Unknown())
			}
		},
		note:  p.Note,
		touch: p.Tick,
	}
}

// newItemReporter is the reporter of one item of a run (a row's Replan).
func newItemReporter(ic *tasks.ItemRC) *rcReporter {
	return &rcReporter{
		ctx:      ic.Context(),
		log:      ic.Log(),
		progress: func(int64, int64, bool) {},
		note:     func(string) {},
		touch:    func() {},
	}
}

// UpdateProgress reports current of total (total <= 0 is unknown) and, when
// message is not empty, the run's status line.
func (r *rcReporter) UpdateProgress(current, total int, message string) error {
	r.progress(int64(current), int64(total), total > 0)
	if message != "" {
		r.note(message)
	}
	return nil
}

// Log writes to the run's log at level.
func (r *rcReporter) Log(level slog.Level, message string, attrs ...slog.Attr) error {
	r.log.LogAttrs(r.ctx, level, message, attrs...)
	return nil
}

// Logger is the run's logger.
func (r *rcReporter) Logger() *slog.Logger { return r.log }

// SetCurrentItem stamps the run's liveness; the label itself is the
// executor's (it labels each item by its row).
func (r *rcReporter) SetCurrentItem(string) { r.touch() }

// TouchLiveness stamps the run's liveness without reporting progress.
func (r *rcReporter) TouchLiveness() { r.touch() }
