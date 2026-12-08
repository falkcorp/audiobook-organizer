// file: internal/server/library_scan_probe_on_core_test.go
// version: 1.0.1
// guid: 6e1a4c97-3d28-4f5b-9a70-b8c2e5d1f346
// last-edited: 2026-12-06

package server

import (
	"context"
	"errors"
	"iter"
	"testing"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/stretchr/testify/require"
)

type scanRunsClient struct {
	tasks.Client
	q    tasks.RunQuery
	runs []tasks.RunView
	err  error
}

func (c *scanRunsClient) Runs(_ context.Context, q tasks.RunQuery) iter.Seq2[tasks.RunView, error] {
	c.q = q
	return func(yield func(tasks.RunView, error) bool) {
		if c.err != nil {
			yield(tasks.RunView{}, c.err)
			return
		}
		for _, v := range c.runs {
			if !yield(v, nil) {
				return
			}
		}
	}
}

// The probe asks core for one running or stopping library.scan run.
func TestCoreLibraryScanProbe_AsksForARunningScan(t *testing.T) {
	c := &scanRunsClient{}
	p := coreLibraryScanProbe{client: func() tasks.Client { return c }}
	require.False(t, p.LibraryScanRunning())
	require.Equal(t, []tasks.Kind{"books.library.scan", "books.library.scan-full"}, c.q.Kinds, "the full sweep is a library scan too")
	require.Equal(t, []tasks.RunState{tasks.StateRunning, tasks.StateStopping}, c.q.States)
	require.Equal(t, 1, c.q.Limit)

	c.runs = []tasks.RunView{{ID: "scan-1", State: tasks.StateRunning}}
	require.True(t, p.LibraryScanRunning())

	c.runs, c.err = nil, errors.New("store down")
	require.False(t, p.LibraryScanRunning(), "an unreadable store does not hold the backfill forever")
}

// Without the tasks flip's client there is no probe; with no client yet the
// probe answers not running.
func TestCoreLibraryScanProbe_Wiring(t *testing.T) {
	require.Nil(t, (&Server{}).libraryScanProbe())
	require.False(t, coreLibraryScanProbe{client: func() tasks.Client { return nil }}.LibraryScanRunning())
}
