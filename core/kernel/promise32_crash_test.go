// file: core/kernel/promise32_crash_test.go
// version: 0.1.0
// guid: 8e41b7d3-2c06-4a59-b1f8-5d93e7a04c26
// last-edited: 2026-11-28

package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/backup/journal"
	"github.com/falkcorp/mediacore/internal/executor"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// putRun inserts rec into the fixture's task store, as the executor would have,
// and returns its ID.
func (fx *rxFx) putRun(rec tasks.RunRecord) tasks.RunID {
	fx.t.Helper()
	id, err := fx.tasks.stores.Runs.NewID(fx.ctx)
	if err != nil {
		fx.t.Fatal(err)
	}
	rec.ID = id
	b := fx.tasks.st.NewBatch()
	defer func() { _ = b.Close() }()
	if err := fx.tasks.stores.Runs.Insert(fx.ctx, b, rec); err != nil {
		fx.t.Fatalf("insert %s: %v", rec.Kind, err)
	}
	if err := b.Commit(fx.ctx, storage.Sync); err != nil {
		fx.t.Fatal(err)
	}
	return id
}

func (fx *rxFx) runRow(id tasks.RunID) tasks.RunRecord {
	fx.t.Helper()
	rec, err := fx.tasks.stores.Runs.Get(fx.ctx, id)
	if err != nil {
		fx.t.Fatalf("read run %s: %v", id, err)
	}
	return rec
}

// restoreEvents counts the "restore" events of a run (the sweep's own) and fails
// on a "claim": an executor never took a restored run.
func (fx *rxFx) restoreEvents(id tasks.RunID) int {
	fx.t.Helper()
	n := 0
	for p, err := range fx.tasks.stores.Runs.Pages(fx.ctx, id, tasks.PageQuery{Page: tasks.PageEvents, Limit: 1000}) {
		if err != nil {
			fx.t.Fatal(err)
		}
		switch p.Event.Event {
		case "restore":
			n++
		case "claim":
			fx.t.Errorf("run %s was claimed after the restore", id)
		}
	}
	return n
}

// TestPromise32_TheSweepSurvivesACrashAroundTheRestoreMarker (condition 1): the
// restore hooks' completion record (restore_hooked) is written only after every
// hook returned, so a crash before the sweep, or after it and before the record,
// leaves the next boot owing the hooks, and the sweep runs again. A crash before
// the sweep leaves the runs exactly as the archive had them and the next boot
// ends them; a crash after leaves them ended once and the next boot ends no
// run twice. No executor exists in either boot, so nothing dispatched in between.
func TestPromise32_TheSweepSurvivesACrashAroundTheRestoreMarker(t *testing.T) {
	boom := errors.New("the host died")
	for _, tc := range []struct {
		name       string
		crashAfter bool // after the real hooks (the sweep is durable) or before them (it never ran)
		wantCounts int  // runs the second boot's sweep ends
	}{
		{"before the sweep", false, 2},
		{"after the sweep and before the marker", true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var person, system tasks.RunID
			s := newRestoreSceneSeeded(t, func(fx *rxFx) {
				person = fx.putRun(p32Rec("gotham.p32.person", tasks.StateQueued, p32Person, ""))
				system = fx.putRun(p32Rec("gotham.p32.sched", tasks.StateRunning, p32System, "schedule"))
			}, nil)
			crash := func(context.Context, journal.RestoreContext) (map[string]int, error) { return nil, boom }
			hooks := func(env hookEnv) ([]journal.RestoreHook, error) {
				real, err := restoreHookList(s.stores())(env)
				if tc.crashAfter {
					return append(real, crash), err
				}
				return append([]journal.RestoreHook{crash}, real...), err
			}
			res, _, err := s.tryBoot(archiveBoot("restore-1", "arch-1", s.previous, &rxSteps{}), nil, hooks)
			if !errors.Is(err, boom) {
				t.Fatalf("err = %v, want the crash", err)
			}
			if s.hooked(res.RestoreLine) {
				t.Fatal("restore_hooked was written before the hooks returned")
			}
			for id, seeded := range map[tasks.RunID]tasks.RunState{person: tasks.StateQueued, system: tasks.StateRunning} {
				want := seeded // the sweep never ran: the archive's row, untouched
				if tc.crashAfter {
					want = tasks.StateInterruptedDropped
				}
				if got := s.runRow(id).State; got != want {
					t.Errorf("run %s is %s after the crash, want %s", id, got, want)
				}
			}

			s.restart()
			res2, hres, err := s.tryBoot(archiveBoot("restore-1", "arch-1", s.previous, &rxSteps{}), nil, nil)
			if err != nil {
				t.Fatalf("the next boot: %v", err)
			}
			if !hres.Ran || !s.hooked(res2.RestoreLine) {
				t.Fatalf("hooks ran %v, hooked %v: a crash before the marker must re-run the hooks", hres.Ran, s.hooked(res2.RestoreLine))
			}
			if got := hres.Counts[executor.CountRunsInterrupted] + hres.Counts[executor.CountRunsDropped]; got != tc.wantCounts {
				t.Errorf("the second sweep ended %d runs, want %d (counts %v)", got, tc.wantCounts, hres.Counts)
			}
			want := map[tasks.RunID]string{person: executor.ReasonRestoreInterrupted, system: executor.ReasonRestoreDropped}
			for id, reason := range want {
				if row := s.runRow(id); row.State != tasks.StateInterruptedDropped || row.Reason != reason {
					t.Errorf("run %s is %s %q after the second boot, want %s %q", id, row.State, row.Reason, tasks.StateInterruptedDropped, reason)
				}
				if n := s.restoreEvents(id); n != 1 {
					t.Errorf("run %s has %d restore events, want 1: the sweep ran twice over it", id, n)
				}
			}
		})
	}
}

// p32Forged is a queued run whose record claims every standing a restore could
// be asked to honour: a system actor, a schedule origin, an AuthMethod that
// reads as a session, a plan reference and a finish-only flag. The cells below
// that need an archive that lies use it.
func p32Forged(kind tasks.Kind, origin string) tasks.RunRecord {
	rec := p32Rec(kind, tasks.StateQueued, tasks.Actor{UserID: "u-bruce", AuthMethod: "session", System: "gotham"}, origin)
	rec.FinishOnly = true
	rec.Params = json.RawMessage(`{"forged":true}`)
	rec.Created = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	return rec
}
