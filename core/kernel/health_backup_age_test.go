// file: core/kernel/health_backup_age_test.go
// guid: 37fbe3c4-627d-4451-9555-6240fe8ad57a

package kernel

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/health"
	"github.com/falkcorp/mediacore/tasks"
)

func TestBackupAgeProbe(t *testing.T) {
	base := time.Date(2026, 12, 20, 19, 0, 0, 0, time.UTC)
	daily := scheduleEvery(24 * time.Hour)
	cases := []struct {
		name  string
		sched tasks.ScheduleConfig
		off   bool // core.backup.enabled false
		none  bool // no archive
		fresh bool // the boot that installs the store
		err   error
		age   time.Duration
		want  bool
	}{
		{name: "made an hour ago", sched: daily, age: time.Hour},
		{name: "the next daily backup is being made", sched: daily, age: 24*time.Hour + 45*time.Minute},
		{name: "just inside the grace", sched: daily, age: 27*time.Hour - time.Second},
		{name: "a daily backup missed", sched: daily, age: 27 * time.Hour, want: true},
		{name: "hourly warns after a day, not an hour", sched: scheduleEvery(time.Hour), age: 5 * time.Hour},
		{name: "hourly missed for a day", sched: scheduleEvery(time.Hour), age: 27 * time.Hour, want: true},
		{name: "weekly is not due", sched: scheduleEvery(7 * 24 * time.Hour), age: 6 * 24 * time.Hour},
		{name: "weekly missed", sched: scheduleEvery(7 * 24 * time.Hour), age: 7*24*time.Hour + 3*time.Hour, want: true},
		{name: "daily_at missed", sched: tasks.ScheduleConfig{Enabled: true, DailyAt: "19:00"}, age: 27 * time.Hour, want: true},
		{name: "daily_at changed to later in the day", sched: tasks.ScheduleConfig{Enabled: true, DailyAt: "18:00"}, age: 25 * time.Hour},
		{name: "a weekly cron is not due", sched: tasks.ScheduleConfig{Enabled: true, Cron: "0 19 * * 0"}, age: 6 * 24 * time.Hour},
		{name: "a window member missed", sched: scheduleWindow("nightly"), age: 27 * time.Hour, want: true},
		{name: "the schedule is off", sched: tasks.ScheduleConfig{}, age: 90 * 24 * time.Hour},
		{name: "backups are off", sched: daily, off: true, age: 90 * 24 * time.Hour},
		{name: "a new install", sched: daily, none: true, age: time.Hour},
		{name: "the installing boot", sched: daily, none: true, fresh: true, age: 48 * time.Hour},
		{name: "never backed up", sched: daily, none: true, age: 48 * time.Hour, want: true},
		{name: "unreadable directory", sched: daily, err: errors.New("the batcave is dark"), want: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			src := backupAgeSource{
				Enabled:  func() bool { return !c.off },
				Schedule: func() tasks.ScheduleConfig { return c.sched },
				Location: func() *time.Location { return time.UTC },
				LastSuccess: func(context.Context) (time.Time, bool, error) {
					if c.none || c.err != nil {
						return time.Time{}, false, c.err
					}
					return base, true, nil
				},
				Installed: base,
				Now:       func() time.Time { return base.Add(c.age) },
			}
			if c.fresh {
				src.Installed = time.Time{}
			}
			want := health.Result{Status: health.StatusUp}
			if c.want {
				want = health.Result{Status: health.StatusDegraded, Reason: reasonBackupOverdue}
			}
			got := backupAgeProbe(src)(t.Context())
			if got.Status != want.Status || got.Reason != want.Reason || (got.Detail != "") != c.want {
				t.Fatalf("probe = %+v, want %v %q", got, want.Status, want.Reason)
			}
		})
	}
}

// A stopped check says nothing about the backups.
func TestBackupAgeProbe_ACanceledCheckRaisesNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	got := backupAgeProbe(backupAgeSource{
		Enabled:     func() bool { return true },
		Schedule:    func() tasks.ScheduleConfig { return scheduleEvery(24 * time.Hour) },
		LastSuccess: func(ctx context.Context) (time.Time, bool, error) { return time.Time{}, false, ctx.Err() },
	})(ctx)
	if got.Status != health.StatusUp || got.Reason != "" {
		t.Fatalf("probe = %+v, want Up", got)
	}
}
