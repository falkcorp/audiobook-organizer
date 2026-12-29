// file: internal/server/pending_writeback_scan_test.go
// guid: 30a125c0-64ae-44b8-818f-b85d66fbfa4f

package server

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/tasks/taskstest"
	"github.com/stretchr/testify/require"
)

// The writer stands aside for every run that reads the library's files, the
// folder batches of a scan included, and when it cannot tell.
func TestTagWriter_StandsAsideForEveryKindOfScan(t *testing.T) {
	c := &scanRunsClient{}
	h := pendingHead{&Server{taskClient: func() tasks.Client { return c }}}
	require.Empty(t, h.StandAside(""))
	require.ElementsMatch(t, []tasks.Kind{
		"books.library.scan", "books.library.scan-full", "books.library.scan-process",
		"books.library.folder-auto-scan", "books.library.import",
	}, c.q.Kinds)
	require.Equal(t, []tasks.RunState{tasks.StateQueued, tasks.StateRunning, tasks.StateStopping, tasks.StateInterruptedQuiesced}, c.q.States)

	c.runs = []tasks.RunView{{ID: "batch-1", Kind: scanProcessKind, State: tasks.StateQueued}}
	require.Equal(t, "a library scan is on", h.StandAside(""))

	c.runs, c.err = nil, errors.New("store down")
	require.Contains(t, h.StandAside(""), "could not be checked")
}

func TestTagWriter_StopsWhenAScanStarts(t *testing.T) {
	r := newTagWriterRig()
	r.edited(time.Hour, "a", "b", "c")
	r.onWrite = func(context.Context, string) error { r.aside = "a library scan is on"; return nil }
	require.NoError(t, r.start(false))
	require.Len(t, r.writes, 1)
	require.Contains(t, r.summary, "stopped because a library scan is on")

	r.aside, r.onWrite = "", nil
	require.NoError(t, r.start(false))
	require.Len(t, r.writes, 3)
}

// Both keys are held for the whole run and both are let go, also when the
// second cannot be taken.
func TestStandDownBoth(t *testing.T) {
	var log []string
	key := func(name string, takeErr, lost error) t7StandDown {
		return func(context.Context, string) (t7Hold, error) {
			if takeErr != nil {
				return t7Hold{}, takeErr
			}
			log = append(log, "+"+name)
			return t7Hold{
				Check:  func(context.Context) error { return lost },
				Renew:  func() bool { return lost == nil },
				Finish: func(err error) error { log = append(log, "-"+name); return err },
			}, nil
		}
	}
	h, err := t7StandDownBoth(key("scan", nil, nil), key("batches", nil, nil))(t.Context(), "test")
	require.NoError(t, err)
	require.NoError(t, h.Check(t.Context()))
	require.True(t, h.Renew())
	require.NoError(t, h.Finish(nil))
	require.True(t, slices.Equal([]string{"+scan", "+batches", "-batches", "-scan"}, log), "%v", log)

	h, err = t7StandDownBoth(key("scan", nil, nil), key("batches", nil, tasks.ErrHoldLost))(t.Context(), "test")
	require.NoError(t, err)
	require.ErrorIs(t, h.Check(t.Context()), tasks.ErrHoldLost)
	require.False(t, h.Renew())

	log = nil
	_, err = t7StandDownBoth(key("scan", nil, nil), key("batches", errors.New("no"), nil))(t.Context(), "test")
	require.ErrorContains(t, err, "no")
	require.Equal(t, []string{"+scan", "-scan"}, log)
}

type standDownHost struct {
	*t7Host
	keys []tasks.Key
}

type quietHold struct{}

func (quietHold) Release()     {}
func (quietHold) Renew() error { return nil }

func (h *standDownHost) StandDown(k tasks.Key) (tasks.Hold, error) {
	h.keys = append(h.keys, k)
	return quietHold{}, nil
}

// The writer holds down the key every scan kind runs under.
func TestTagWriter_KeepsScansAndTheirBatchesQueued(t *testing.T) {
	deps := t7Deps{StandDownKey: "books.library.scan"}
	h := &standDownHost{t7Host: &t7Host{FakeRun: taskstest.NewFakeRun(t.Context(), "books.library.write-back-pending"), mode: tasks.ModeLive}}
	_, err := tagWriteStandDown(tasks.NewRC(h), deps)(t.Context(), "test")
	require.NoError(t, err)
	s := &Server{}
	for _, d := range []tasks.Definition{s.libraryScanNative(deps, nil), s.libraryScanFullNative(deps, nil), s.scanProcessNative(deps, nil), s.libraryImportNative(deps, nil)} {
		require.Contains(t, h.keys, tasks.CommonOf(d).ConcurrencyKey, "%s can start beside the writer", d.Kind())
	}
}
