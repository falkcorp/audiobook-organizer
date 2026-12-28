// file: internal/repairs/no_standdown_test.go
// guid: 8e1c4a7d-2f95-4b30-a6d8-5c9e0b3f7a12

package repairs

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	"github.com/falkcorp/mediacore/backup"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/tasks/taskstest"
)

// readOnlyFixer opts out of the scan stand-down and writes nothing: it counts
// its applies, as the lost-candidates refetch does its provider calls.
type readOnlyFixer struct {
	*trimFixer
	applied atomic.Int64
}

func (*readOnlyFixer) NoScanStandDown() bool { return true }

func (f *readOnlyFixer) Apply(context.Context, *Writer, Row) error {
	f.applied.Add(1)
	return nil
}

// A NoScanStandDown fixer's apply never asks for the stand-down: a library
// scan is not parked for the length of its run. Every other fixer's does.
func TestRepairsKinds_NoScanStandDownFixerTakesNoStandDown(t *testing.T) {
	s := newMemStore()
	seed(s)
	for _, tc := range []struct {
		f    Fixer
		want int
	}{{&readOnlyFixer{trimFixer: &trimFixer{s: s}}, 0}, {&trimFixer{s: s}, 1}} {
		kt := newKit(t, s, tc.f)
		asked := 0
		run := &modeRun{FakeRun: taskstest.NewFakeRun(t.Context(), kt.kind()), mode: tasks.ModeLive,
			standDown: func(tasks.Key) (tasks.Hold, error) { asked++; return &recordedHold{}, nil }}
		_, err := kt.k.runState(tasks.NewRC(run))
		require.NoError(t, err)
		require.Equal(t, tc.want, asked, "%T", tc.f)
	}
}

func TestRepairsKinds_NoScanStandDownFixerApplies(t *testing.T) {
	s := newMemStore()
	seed(s)
	f := &readOnlyFixer{trimFixer: &trimFixer{s: s}}
	kt := newKit(t, s, f)
	kt.plan(t.Context())
	require.Equal(t, []string{"b1", "b2"}, kt.apply(t.Context(), []string{"b1", "b2"}).Applied)
	require.EqualValues(t, 2, f.applied.Load())
}

// The opt-out is enforced: a NoScanStandDown fixer that writes anyway is
// refused by the Writer, and the book is left as it was.
type writingNoStandDown struct{ *trimFixer }

func (writingNoStandDown) NoScanStandDown() bool { return true }

func TestRepairsKinds_NoScanStandDownWriterRefusesWrites(t *testing.T) {
	s := newMemStore()
	seed(s)
	f := writingNoStandDown{&trimFixer{s: s}}
	kt := newKit(t, s, f)
	kt.plan(t.Context())
	before := s.title("b1")
	res := kt.apply(t.Context(), []string{"b1"})
	require.ErrorIs(t, res.Failed["b1"], ErrNoWritesWriter)
	require.Equal(t, before, s.title("b1"))

	w := NewWriter(s, s, "t", "bulk_update", "rp-")
	w.restrictToNothing()
	_, err := w.AddBookTag("b1", "franchise:x", "src")
	require.ErrorIs(t, err, ErrNoWritesWriter)
}

type repairPoints struct {
	backup.RestorePoints
	takes, releases int
}

func (*repairPoints) List(context.Context) ([]backup.Point, error) { return nil, nil }
func (p *repairPoints) Take(context.Context, string, string) (backup.Point, error) {
	p.takes++
	return backup.Point{Name: "before"}, nil
}
func (p *repairPoints) Release(context.Context, string) error { p.releases++; return nil }

// An apply takes one restore point before its first row and releases it when it
// went well; a fixer that writes no library row takes none.
func TestRepairsKinds_ApplyTakesARestorePoint(t *testing.T) {
	s := newMemStore()
	for _, tc := range []struct {
		f    Fixer
		want int
	}{{&readOnlyFixer{trimFixer: &trimFixer{s: s}}, 0}, {&trimFixer{s: s}, 1}} {
		kt := newKit(t, s, tc.f)
		points := &repairPoints{}
		kt.k.deps.RestorePoints = points
		_, _, _, spec := kt.k.definition().(interface {
			ExecutorRunners() (func(json.RawMessage) (any, error), *tasks.TaskSpec[any, json.RawMessage], *tasks.BatchSpec[any, any, json.RawMessage], *tasks.FixerSpec[any, any])
		}).ExecutorRunners()
		rc, _ := liveRC(t.Context(), kt.kind())
		name, finish := spec.BeginApply(rc)
		require.Equal(t, tc.want, points.takes, "%T", tc.f)
		if tc.want == 0 {
			require.Empty(t, name)
			continue
		}
		require.Equal(t, "before", name)
		require.Nil(t, finish(2, 0, 0, false), "nothing went wrong, so nothing is offered")
		require.Equal(t, 1, points.releases)
	}
}

// Writes implements Fixer: it writes nothing.
func (f *readOnlyFixer) Writes() []bookres.Resource { return nil }
