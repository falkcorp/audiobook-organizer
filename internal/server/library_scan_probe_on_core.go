// file: internal/server/library_scan_probe_on_core.go
// version: 1.0.2
// guid: 2b6d8f41-9a3c-4e57-b1d0-7c4e5a9f2d83
// last-edited: 2026-12-07

package server

import (
	"context"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/mediacore/tasks"
)

// libraryScanKinds are the native library.scan and its full sweep, which
// shares the scan's body and key (kinds_t7.go; the maintenance plugin's
// nativeScanNotWhile names the same two). HEAD ran both as library.scan, so
// HEAD's probe saw either.
var libraryScanKinds = []tasks.Kind{"books.library.scan", "books.library.scan-full"}

// libraryScanProbeTimeout bounds one probe read: the window backfill asks
// between batches and the worker hub on each lease call, so a slow store
// must not stall either.
const libraryScanProbeTimeout = 5 * time.Second

// coreLibraryScanProbe reports whether a library scan run (either kind) is
// running or still stopping (F5-18): acoustid.window-backfill and its worker hub
// yield to it, as they yielded to HEAD's registry.LibraryScanRunning before
// the tasks flip moved the scan onto core. A read error answers "not
// running", as HEAD's probe could not fail: the scan's own stand-down
// (rc.StandDown) still guards the files the scan rewrites.
type coreLibraryScanProbe struct {
	client func() tasks.Client
}

func (p coreLibraryScanProbe) LibraryScanRunning() bool {
	c := p.client()
	if c == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), libraryScanProbeTimeout)
	defer cancel()
	for _, err := range c.Runs(ctx, tasks.RunQuery{
		Kinds:     libraryScanKinds,
		RunFilter: tasks.RunFilter{States: []tasks.RunState{tasks.StateRunning, tasks.StateStopping}, Limit: 1},
	}) {
		if err != nil {
			coreRunsLog.Warn("library scan probe: reading core runs failed: %s", logger.SanitizeLogValue(err.Error()))
			return false
		}
		return true
	}
	return false
}

// libraryScanProbe is the probe the acoustid plugin yields to: core's runs
// under the tasks flip, none without it.
func (s *Server) libraryScanProbe() interface{ LibraryScanRunning() bool } {
	if s.tasksOnCore == nil || s.taskClient == nil {
		return nil
	}
	return coreLibraryScanProbe{client: s.taskClient}
}
