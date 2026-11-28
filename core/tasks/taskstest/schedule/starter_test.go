// file: core/tasks/taskstest/schedule/starter_test.go
// version: 0.1.0
// guid: c3f81e5a-7b24-4d96-a0c8-52e9d1b7f340
// last-edited: 2026-11-28

package schedule_test

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/tasks/taskstest/schedule"
)

// recordingTB is a testing.TB whose Fatalf records the message and ends the
// goroutine, so a cell can observe that the harness failed the test without
// failing its own.
type recordingTB struct {
	testing.TB
	msg string
}

func (r *recordingTB) Fatalf(format string, args ...any) {
	r.msg = strings.TrimSpace(strings.ReplaceAll(fmt.Sprintf(format, args...), "\n", " "))
	runtime.Goexit()
}

// runRecorded runs the harness on a goroutine of its own (Fatalf ends it) and
// returns the Fatalf message, "" when the run finished without one.
func runRecorded(t *testing.T, cfg schedule.Config) string {
	t.Helper()
	rec := &recordingTB{TB: t}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defs := []tasks.Definition{gothamTask("gotham.patrol", tasks.ScheduleFromConfig("modules.gotham.watch.schedules.patrol"))}
		schedule.Run(rec, defs, cfg, []schedule.Step{{At: at(1, 12, 0)}})
	}()
	<-done
	return rec.msg
}

// TestScheduleHarness_StarterIsRequired: the scheduler's starts carry the schedule
// origin only through a stager the test hands in (Config.Starter), so a harness
// run with none fails the test rather than starting through the plain executor,
// whose starts carry no origin and would read as a different scheduler.
func TestScheduleHarness_StarterIsRequired(t *testing.T) {
	if got := runRecorded(t, schedule.Config{}); !strings.Contains(got, "Config.Starter is required") {
		t.Errorf("a nil Config.Starter: the harness said %q, want a Fatalf naming Config.Starter", got)
	}
}

// TestScheduleHarness_StarterErrorFailsTheRun: a Starter that refuses fails the
// test with its error.
func TestScheduleHarness_StarterErrorFailsTheRun(t *testing.T) {
	boom := errors.New("no handle for this build")
	got := runRecorded(t, schedule.Config{Starter: func(tasks.Executor) (tasks.Stager, error) { return nil, boom }})
	if !strings.Contains(got, boom.Error()) {
		t.Errorf("a Starter that errors: the harness said %q, want a Fatalf carrying %q", got, boom)
	}
}
