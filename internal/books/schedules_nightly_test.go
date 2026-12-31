// file: internal/books/schedules_nightly_test.go
// guid: fff1c6e5-6fab-4b9d-a1ba-bc3e24f262b0

package books

import (
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/config"
	"github.com/falkcorp/mediacore/tasks"
)

// nightlySafeJobs is every schedule that is on by default in the nightly window,
// with why an unattended night may run it. Owner rule, 2026-12-30: the window is
// on by default and only safe jobs are enabled in it. A job that deletes, merges,
// moves or renames library books or files, or spends money, does not belong here:
// give its schedule Enabled: false and let the operator switch it on.
var nightlySafeJobs = map[string]string{
	"ai_journal_prune":          "deletes old AI call journal rows",
	"backfill_file_hashes":      "reads files, stores hashes that are missing",
	"cleanup_activity_log":      "deletes old activity log rows",
	"cleanup_old_backups":       "deletes the app's own .bak copies past their retention",
	"file_integrity_check":      "reads and reports",
	"library_scan":              "in the window only with maintenance.library_scan, which is off by default",
	"library_size_refresh":      "recounts sizes",
	"mark_missing_files":        "sets a flag, refuses when too many files are gone",
	"orphan_book_files_cleanup": "reads and reports",
	"reports_prune":             "deletes old report files the app wrote",
	"temp_file_cleanup":         "deletes the app's own temporary files",
	"tombstone_cleanup":         "shortens merged-author redirects",
}

func TestNightlyDefaults_OnlySafeJobs(t *testing.T) {
	v := reflect.ValueOf(schedulerDefaults().Schedules)
	var on []string
	for f, fv := range v.Fields() {
		c := fv.Interface().(tasks.ScheduleConfig)
		if c.Enabled && c.Window != "" {
			name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			on = append(on, name)
		}
	}
	slices.Sort(on)
	if want := slices.Sorted(maps.Keys(nightlySafeJobs)); !slices.Equal(on, want) {
		t.Fatalf("on by default in the nightly window:\n got %v\nwant %v\n(only jobs reviewed as safe; see nightlySafeJobs)", on, want)
	}
	if maintenanceDefaults().LibraryScan {
		t.Error("maintenance.library_scan is on by default: the library scan would join the window")
	}
}

type nightlyConfig map[config.Path]any

func (c nightlyConfig) Lookup(p config.Path) (config.KeyState, bool) {
	v, ok := c[p]
	if !ok {
		return config.KeyState{}, false
	}
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return config.KeyState{Effective: raw}, true
}

func TestNightlyWindowEnd(t *testing.T) {
	const zone = "America/New_York"
	loc, err := time.LoadLocation(zone)
	if err != nil {
		t.Fatal(err)
	}
	at := func(day, h, m int) time.Time { return time.Date(2026, 12, day, h, m, 0, 0, loc) }
	for _, tc := range []struct {
		name       string
		start, end int
		now, want  time.Time
	}{
		{"inside", 1, 4, at(30, 1, 0), at(30, 4, 0)},
		{"last minute", 1, 4, at(30, 3, 59), at(30, 4, 0)},
		{"closed at the end", 1, 4, at(30, 4, 0), time.Time{}},
		{"before", 1, 4, at(30, 0, 59), time.Time{}},
		{"wraps, evening", 23, 4, at(30, 23, 30), at(31, 4, 0)},
		{"wraps, morning", 23, 4, at(31, 2, 0), at(31, 4, 0)},
		{"wraps, daytime", 23, 4, at(31, 12, 0), time.Time{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := ScheduleDeps{Config: nightlyConfig{
				gateTasksWindows:  map[string]any{"nightly": map[string]any{"start": tc.start, "end": tc.end, "enabled": true}},
				gateTasksTimezone: zone,
			}}
			// The scheduler's clock may be in any zone.
			if got := d.nightlyWindowEnd(tc.now.UTC()); !got.Equal(tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
	if got := (ScheduleDeps{}).nightlyWindowEnd(at(30, 2, 0)); !got.IsZero() {
		t.Fatalf("without a config: %v, want none", got)
	}
}
