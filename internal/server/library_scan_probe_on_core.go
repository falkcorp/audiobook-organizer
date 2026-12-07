// file: internal/server/library_scan_probe_on_core.go
// version: 1.0.0
// guid: 2b6d8f41-9a3c-4e57-b1d0-7c4e5a9f2d83
// last-edited: 2026-12-07

package server

import (
	"context"
	"log/slog"
	"time"

	"github.com/falkcorp/mediacore/tasks"
)

// libraryScanKind is the native library.scan (kinds_t7.go).
const libraryScanKind = tasks.Kind("books.library.scan")

// libraryScanProbeTimeout bounds one probe read: the window backfill asks
// between batches and the worker hub on each lease call, so a slow store
// must not stall either.
const libraryScanProbeTimeout = 5 * time.Second

// coreLibraryScanProbe reports whether a books.library.scan run is running
// or still stopping (F5-18): acoustid.window-backfill and its worker hub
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
		Kinds:     []tasks.Kind{libraryScanKind},
		RunFilter: tasks.RunFilter{States: []tasks.RunState{tasks.StateRunning, tasks.StateStopping}, Limit: 1},
	}) {
		if err != nil {
			slog.Warn("library scan probe: reading core runs failed", "error", err)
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
