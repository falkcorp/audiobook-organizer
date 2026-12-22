// file: core/kernel/health_backup_age.go
// guid: 12e5fe65-b961-465f-8944-f18731d859d2

package kernel

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/falkcorp/mediacore/health"
	"github.com/falkcorp/mediacore/internal/schedspec"
	"github.com/falkcorp/mediacore/tasks"
)

// reasonBackupOverdue: the scheduled backup is on and none has succeeded since
// the last one came due. It is a posture token (health's "backup_" family), so
// it reaches only the authenticated status, which the app shows a warning from.
const reasonBackupOverdue = "backup_overdue"

const (
	// backupAgeFloor is the least age that is overdue: a schedule that runs more
	// often than daily still warns only once a day has passed without a backup.
	backupAgeFloor = 24 * time.Hour
	// backupAgeGrace is how long after it came due a backup may take to be made
	// and verified. An archive is dated from its start, so a daily one is always
	// a little over a day old when the next finishes, and a restart in the middle
	// makes that one start over.
	backupAgeGrace = 3 * time.Hour
	// backupAgeInterval spaces the probe out: it reads the backup directory.
	backupAgeInterval = 5 * time.Minute
)

// backupAgeSource is what the probe reads, each read again on every check.
type backupAgeSource struct {
	Enabled  func() bool
	Schedule func() tasks.ScheduleConfig
	// Location is core.tasks.timezone, the zone a daily or cron schedule is read
	// in.
	Location    func() *time.Location
	LastSuccess func(context.Context) (time.Time, bool, error)
	// Installed is when the store was installed: with no backup yet, a new
	// install is not overdue until its first one had time to be made.
	Installed time.Time
	Now       func() time.Time
}

// backupDue is when the backup after one made at last comes due under c. A
// window member's or an unreadable schedule's is a day later.
func backupDue(c tasks.ScheduleConfig, last time.Time, loc *time.Location) time.Time {
	due := last.Add(backupAgeFloor)
	next := due
	var cron schedspec.Cron
	err := errors.New("no cron")
	switch {
	case c.Every != 0:
		next = last.Add(c.Every.Std())
	case c.DailyAt != "":
		cron, err = schedspec.ParseDailyAt(c.DailyAt)
	case c.Cron != "":
		cron, err = schedspec.ParseCron(c.Cron)
	}
	if err == nil {
		if t, ok := cron.Next(last, loc); ok {
			next = t
		}
	}
	if next.After(due) {
		return next
	}
	return due
}

// backupAgeProbe reports reasonBackupOverdue, Degraded, while the scheduled
// backup is on and the newest successful one is older than its schedule allows.
// A backup directory that cannot be read is reported the same way: whether
// there is a recent backup is then unknown.
func backupAgeProbe(src backupAgeSource) func(context.Context) health.Result {
	return func(ctx context.Context) health.Result {
		up := health.Result{Status: health.StatusUp}
		sched := src.Schedule()
		if !src.Enabled() || !sched.Enabled {
			return up
		}
		overdue := func(detail string) health.Result {
			return health.Result{Status: health.StatusDegraded, Reason: reasonBackupOverdue, Detail: detail}
		}
		last, ok, err := src.LastSuccess(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return up // the check was stopped, which says nothing about the backups
			}
			return overdue("the backup directory cannot be read")
		}
		if !ok {
			if src.Installed.IsZero() {
				return up
			}
			last = src.Installed
		}
		if src.Now().Before(backupDue(sched, last, src.Location()).Add(backupAgeGrace)) {
			return up
		}
		if !ok {
			return overdue("no backup has succeeded")
		}
		return overdue(fmt.Sprintf("the last successful backup was made at %s", last.UTC().Format(time.RFC3339)))
	}
}
