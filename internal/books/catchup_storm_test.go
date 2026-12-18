// file: internal/books/catchup_storm_test.go
// guid: cf7cba50-f8bf-4d86-b847-a0f8945d0ad3

//go:build schedparity

package books

import (
	"context"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/books/kindrename"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/stretchr/testify/require"
	"slices"
	"strings"
	"testing"
	"time"
)

func stormFixtureClocks(t *testing.T) map[tasks.Kind]tasks.Clock {
	t.Helper()
	ctx := context.Background()
	dir := copyR2Store(t)
	db, _ := r2StoreTasksDB(t)
	defer func() { require.NoError(t, db.Close()) }()
	ro, err := db.Admin().OpenReadOnly(ctx, r2StoreDB(dir))
	require.NoError(t, err)
	defer func() { require.NoError(t, ro.Close()) }()
	ks, err := ro.Keyspace(r2StoreTasksOwner)
	require.NoError(t, err)
	clocks := tasks.NativeStores(ks).Clocks
	out := map[tasks.Kind]tasks.Clock{}
	for _, row := range r2StoreClockRows() {
		c, ok, err := clocks.Get(ctx, row.Kind)
		require.NoError(t, err)
		require.True(t, ok, string(row.Kind))
		out[row.Kind] = c
	}
	_, ok, err := clocks.Get(ctx, r2StoreUnclocked)
	require.NoError(t, err)
	require.False(t, ok)
	return out
}

// TestCutover_NoCatchUpStorm: HEAD runs a day and a half (its window
// 23:00-24:00 Gotham, run once at 23:30 on the last evening; db_optimize on;
// the last weekly sweep 160 hours before the cutover), M4 imports its settings
// rows, and core's scheduler starts over the imported clocks at 23:45 beside
// HEAD restarted over its own rows, with metadata_refresh switched on at that
// restart so one enabled kind has no clock at all (seeded at the boot's
// first poll, first run one interval later). On that first boot only the on-start
// kinds fire; no kind fires before its next due instant from HEAD's clock
// (LastDue + every) and each fires exactly then: the full sweep at last_run +
// 168h, both db_optimize halves at the last tick + 24h, with no gap; the
// window, imported west of UTC as the run's local midnight, does not open
// again that evening and opens the next one at 23:00.
func TestCutover_NoCatchUpStorm(t *testing.T) {
	head := withHead(t, parityBase(t), map[string]any{
		"maintenance.window_start": 23, "maintenance.window_end": 0,
		"scheduled.db_optimize.enabled": true,
	})
	cut := time.Date(2030, 3, 5, 23, 45, 0, 0, parityZone) // Tuesday
	var pre []time.Time
	for at := parityStart; !at.After(time.Date(2030, 3, 5, 22, 0, 0, 0, parityZone)); at = at.Add(time.Hour) {
		pre = append(pre, at)
	}
	windowRun := time.Date(2030, 3, 5, 23, 30, 0, 0, parityZone)
	pre = append(pre, windowRun)
	sweepDue := time.Date(2030, 3, 6, 8, 0, 0, 0, parityZone)
	lastSweep := sweepDue.Add(-168 * time.Hour)
	// metadata_refresh is switched on with the cutover's restart, so HEAD's
	// rows hold no clock for it: the first poll seeds it and the first run
	// is one interval later, on both sides.
	enableAtCut := map[string]any{"scheduled.metadata_refresh.enabled": true, "scheduled.metadata_refresh.interval": 120}
	const unclocked tasks.Kind = "books.maintenance.metadata-refresh"
	steps := []parityStep{{at: cut, edit: enableAtCut}}
	for at := time.Date(2030, 3, 6, 0, 0, 0, 0, parityZone); !at.After(time.Date(2030, 3, 7, 1, 0, 0, 0, parityZone)); at = at.Add(time.Hour) {
		steps = append(steps, parityStep{at: at})
	}
	res := runParity(t, parityScenario{
		head: head, setup: paritySetup{dedup: true, activity: true, metadata: true}, steps: steps, pre: pre, clocks: stormFixtureClocks(t),
		settings: map[string]string{"library_scan_full_last_run": lastSweep.UTC().Format(time.RFC3339)},
	})
	for _, d := range res.diffs {
		t.Error(d)
	}

	// HEAD's history did what the scenario says.
	if got := res.settings["maintenance_window_last_run"]; got != "2030-03-05" {
		t.Fatalf("HEAD's window clock = %q, want its 23:30 run's local date 2030-03-05", got)
	}
	compactTick, err := time.Parse(time.RFC3339, res.settings["scheduled_task_last_tick.db_optimize"])
	if err != nil {
		t.Fatalf("HEAD's db_optimize clock: %v", err)
	}

	// The imported clocks.
	clock := func(k tasks.Kind) tasks.Clock {
		c, ok := res.imported[k]
		if !ok {
			t.Fatalf("R2 stored no clock for %s", k)
		}
		return c
	}
	if c := clock(tasks.WindowKind("nightly")); !c.LastDue.Equal(time.Date(2030, 3, 5, 0, 0, 0, 0, parityZone)) {
		t.Errorf("window clock LastDue = %s, want the run's local midnight 2030-03-05T00:00-05:00", c.LastDue)
	}
	if c := clock(kindrename.FullSweepKind); !c.LastDue.Equal(lastSweep) {
		t.Errorf("full sweep clock LastDue = %s, want last_run %s", c.LastDue, lastSweep)
	}
	for _, k := range []tasks.Kind{"core.storage.compact", "books.maintenance.aux-store-compact"} {
		if c := clock(k); !c.LastDue.Equal(compactTick) {
			t.Errorf("%s clock LastDue = %s, want db_optimize's tick %s", k, c.LastDue, compactTick)
		}
	}

	// First boot: only the on-start kinds, and HEAD's boot ops (startBackfills
	// enqueued each at every boot; they are not a catch-up).
	wantBoot := []string{
		"enqueue books.maintenance.purge-deleted on_start",
		"enqueue books.maintenance.temp-file-cleanup on_start",
		"enqueue books.maintenance.transcode-temp-cleanup on_start",
	}
	for _, d := range bootScheduleDecls {
		wantBoot = append(wantBoot, fmt.Sprintf("enqueue %s on_start", d.kind))
	}
	slices.Sort(wantBoot)
	if !slices.Equal(res.core[0], wantBoot) || !slices.Equal(res.head[0], wantBoot) {
		t.Errorf("first boot at %s: core %v, HEAD %v, want only %v", cut.Format(time.RFC3339), res.core[0], res.head[0], wantBoot)
	}

	// Every imported interval clock: nothing before LastDue + every, then a
	// fire at the first step at or after it. A kind core ran at the boot
	// (difference (l)) is re-anchored there: its first scheduled fire is one
	// interval after the cutover's boot, and never before HEAD's due instant.
	if _, ok := res.imported[unclocked]; ok {
		t.Fatalf("R2 stored a clock for %s, which HEAD never ran", unclocked)
	}
	view := coreViewOf(t, withHead(t, head, enableAtCut))
	startedAtBoot := func(k tasks.Kind) bool {
		return slices.Contains(res.core[0], fmt.Sprintf("enqueue %s on_start", k))
	}
	firstFire := func(k tasks.Kind) (time.Time, bool) {
		for i, st := range steps {
			if slices.Contains(res.core[i], fmt.Sprintf("enqueue %s schedule", k)) {
				return st.at, true
			}
		}
		return time.Time{}, false
	}
	checked := map[tasks.Kind]time.Time{}
	for _, d := range scheduleDecls {
		c, ok := res.imported[d.kind]
		sc := view.schedules[scheduleKeyPrefix+d.key]
		if !sc.Enabled || sc.Every <= 0 {
			continue
		}
		if !ok && d.kind != unclocked {
			continue
		}
		every := time.Duration(sc.Every)
		// A kind with no clock on record is seeded by the boot's first poll
		// (the cutover instant): it runs one interval later, never at once.
		base := cut
		if ok && !startedAtBoot(d.kind) {
			base = c.LastDue
		}
		headDue := base.Add(every)
		if ok {
			headDue = c.LastDue.Add(every)
		}
		due := base.Add(every)
		want := time.Time{}
		for _, st := range steps {
			if !st.at.Before(due) {
				want = st.at
				break
			}
		}
		got, fired := firstFire(d.kind)
		switch {
		case fired && got.Before(headDue):
			t.Errorf("%s fired at %s, before HEAD's next due instant %s", d.kind, got, headDue)
		case want.IsZero() && fired:
			t.Errorf("%s fired at %s, before its next due instant %s", d.kind, got, due)
		case !want.IsZero() && (!fired || !got.Equal(want)):
			t.Errorf("%s: first scheduled fire %s (%v), want %s (from %s + %s)", d.kind, got, fired, want, base, every)
		}
		checked[d.kind] = want
	}
	for k, want := range map[tasks.Kind]time.Time{
		kindrename.FullSweepKind:              sweepDue,
		"books.maintenance.aux-store-compact": compactTick.Add(24 * time.Hour),
		unclocked:                             time.Date(2030, 3, 6, 2, 0, 0, 0, parityZone), // seeded 23:45, due 01:45
	} {
		if got, ok := checked[k]; !ok || !got.Equal(want) {
			t.Errorf("%s: due %s (checked %v), want %s", k, got, ok, want)
		}
	}

	// The window: not again that evening, the next one at 23:00.
	for i, st := range steps {
		opened := slices.ContainsFunc(res.core[i], func(l string) bool { return strings.HasPrefix(l, "window ") })
		if want := st.at.Equal(time.Date(2030, 3, 6, 23, 0, 0, 0, parityZone)); opened != want {
			t.Errorf("%s: window opened %v, want %v", st.at.Format(time.RFC3339), opened, want)
		}
	}
}
