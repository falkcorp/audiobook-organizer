// file: internal/books/appconfig/unrep_test.go
// guid: d2f9d0fe-e3a4-4574-9996-277b6be7951d

package appconfig

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	coreconfig "github.com/falkcorp/mediacore/config"
)

// lockedBuffer is a bytes.Buffer safe for a slog handler.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) lines(level string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for line := range strings.SplitSeq(l.b.String(), "\n") {
		if strings.Contains(line, "level="+level) {
			out = append(out, line)
		}
	}
	return out
}

// loggedEngine is an Engine over f whose log is captured, debug included.
func loggedEngine(f *fakeAccess) (*Engine, *lockedBuffer) {
	buf := &lockedBuffer{}
	e := New(f, nil)
	e.log = logger.FromSlog(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	return e, buf
}

// swapRows puts row b before row a in the projection order, so a test proves
// the outcome does not depend on which of two rows is read first.
func swapRows(t *testing.T, e *Engine, a, b string) {
	t.Helper()
	i := slices.IndexFunc(e.rows, func(p projRow) bool { return p.row.Head == a })
	j := slices.IndexFunc(e.rows, func(p projRow) bool { return p.row.Head == b })
	if i < 0 || j < 0 {
		t.Fatalf("rows %s/%s not projected", a, b)
	}
	e.rows[i], e.rows[j] = e.rows[j], e.rows[i]
}

// TestEngine_SharedKeyHeldBySiblingIsNotUnrepresentable: bootstrap_key_ttl and
// bootstrap_key_ttl_days both name core.auth.bootstrap.key_ttl (a Shared
// pair). Core's default, 8h, is no whole number of days, so the _days row
// cannot hold it, but bootstrap_key_ttl does: the value reaches HEAD's Config
// and nothing is lost, so it is not reported unrepresentable and logs no
// error (a debug line at most), whichever row is read first. A value both
// rows hold fills both.
func TestEngine_SharedKeyHeldBySiblingIsNotUnrepresentable(t *testing.T) {
	for _, order := range []string{"table order", "days row first"} {
		t.Run(order, func(t *testing.T) {
			f := newFake()
			f.vals["core.auth.bootstrap.key_ttl"] = json.RawMessage(`"8h"`)
			e, logs := loggedEngine(f)
			if order == "days row first" {
				swapRows(t, e, "bootstrap_key_ttl", "bootstrap_key_ttl_days")
			}
			if err := e.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := e.Snapshot(); got.BootstrapKeyTTL != "8h" || got.BootstrapKeyTTLDays != 0 {
				t.Fatalf("ttl=%q days=%d, want 8h and the days row at its base", got.BootstrapKeyTTL, got.BootstrapKeyTTLDays)
			}
			if u := e.Unrepresentable(); len(u) != 0 {
				t.Errorf("Unrepresentable = %v, want none: bootstrap_key_ttl holds the value", u)
			}
			if errs := logs.lines("ERROR"); len(errs) != 0 {
				t.Errorf("logged errors for a value a sibling row holds: %v", errs)
			}
		})
	}

	f := newFake()
	f.vals["core.auth.bootstrap.key_ttl"] = json.RawMessage(`"24h"`)
	e, _ := loggedEngine(f)
	if err := e.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := e.Snapshot(); got.BootstrapKeyTTL != "24h" || got.BootstrapKeyTTLDays != 1 {
		t.Fatalf("ttl=%q days=%d, want 24h and 1", got.BootstrapKeyTTL, got.BootstrapKeyTTLDays)
	}
}

// TestEngine_UnrepresentableValueNoRowHoldsIsReported: a canonical value no
// HEAD row naming its path can hold (36h of task history, which only
// operation_log_retention_days, in whole days, names) keeps the setting at
// its base, is listed by Unrepresentable and is logged as an error.
func TestEngine_UnrepresentableValueNoRowHoldsIsReported(t *testing.T) {
	f := newFake()
	f.vals["core.tasks.history_retention"] = json.RawMessage(`"36h"`)
	e, logs := loggedEngine(f)
	if err := e.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if u := e.Unrepresentable(); !slices.Equal(u, []string{"operation_log_retention_days"}) {
		t.Fatalf("Unrepresentable = %v", u)
	}
	errs := logs.lines("ERROR")
	if len(errs) != 1 || !strings.Contains(errs[0], "operation_log_retention_days") {
		t.Fatalf("errors logged = %v, want one naming operation_log_retention_days", errs)
	}
}

// TestEngine_ScheduleAtAnOlderPositionKeepsItsInterval: prod's stored
// library_scan (24h, written when the maintenance order had it at 19) is read
// into HEAD's Config, not replaced by the 6h base, and logs no error.
func TestEngine_ScheduleAtAnOlderPositionKeepsItsInterval(t *testing.T) {
	f := newFake()
	f.vals["modules.books.scheduler.schedules.library_scan"] = json.RawMessage(`{"enabled":true,"every":"24h","window":"nightly","order":19}`)
	f.vals["modules.books.scan.periodic_enabled"] = json.RawMessage(`false`)
	e, logs := loggedEngine(f)
	if err := e.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := e.Snapshot().Scheduled.LibraryScan.Interval; got != 1440 {
		t.Errorf("interval = %d minutes, want 1440", got)
	}
	// The schedule key is always enabled; periodic_enabled is the switch, and
	// reading the schedule must not turn a scan that is off back on.
	if e.Snapshot().Scheduled.LibraryScan.Enabled {
		t.Error("the periodic scan reads as on, want off")
	}
	if u := e.Unrepresentable(); len(u) != 0 {
		t.Errorf("Unrepresentable = %v, want none", u)
	}
	if errs := logs.lines("ERROR"); len(errs) != 0 {
		t.Errorf("errors logged: %v", errs)
	}
}

// TestEngine_LibraryScanTurnedOff: a library_scan schedule that is off reads as
// no timer, with no error. Turning the scan on and off again through the
// settings switches the schedule and holds over a restart.
func TestEngine_LibraryScanTurnedOff(t *testing.T) {
	const key, periodic = "modules.books.scheduler.schedules.library_scan", "modules.books.scan.periodic_enabled"
	f := newFake()
	f.vals[key] = json.RawMessage(`{"enabled":false,"every":"24h","window":"nightly","order":19}`)
	f.vals[periodic] = json.RawMessage(`false`)
	// start is a restart: a new Engine over the same stored values.
	start := func(enabled bool, interval int) *Engine {
		t.Helper()
		e, logs := loggedEngine(f)
		if err := e.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := e.Snapshot().Scheduled.LibraryScan; got.Enabled != enabled || got.Interval != interval {
			t.Fatalf("read %+v, want enabled %v, interval %d", got, enabled, interval)
		}
		if u := e.Unrepresentable(); len(u) != 0 {
			t.Errorf("Unrepresentable = %v, want none", u)
		}
		if errs := logs.lines("ERROR"); len(errs) != 0 {
			t.Errorf("errors logged: %v", errs)
		}
		return e
	}
	write := func(e *Engine, v string) {
		t.Helper()
		if _, err := e.Update(t.Context(), config.Actor{}, config.Update{Set: map[string]json.RawMessage{"scheduled.library_scan": json.RawMessage(v)}}); err != nil {
			t.Fatal(err)
		}
	}
	stored := func(on bool, every string) {
		t.Helper()
		var s struct {
			Enabled bool   `json:"enabled"`
			Every   string `json:"every"`
		}
		if err := json.Unmarshal(f.vals[key], &s); err != nil {
			t.Fatal(err)
		}
		if !s.Enabled || s.Every != every || string(f.vals[periodic]) != strconv.FormatBool(on) {
			t.Fatalf("stored %s, periodic %s, want every %q and periodic %v", f.vals[key], f.vals[periodic], every, on)
		}
	}

	e := start(false, 0)
	write(e, `{"enabled":true,"interval":360,"on_startup":false}`)
	stored(true, "6h")
	e = start(true, 360)
	write(e, `{"enabled":false,"interval":0,"on_startup":false}`)
	stored(false, "")
	start(false, 0)
}

// TestEngine_StartsWithASavedPriority: a schedule saved with a window priority
// reads into HEAD's Config on the next start, for every schedule row, and a
// write of the row through the settings keeps the priority.
func TestEngine_StartsWithASavedPriority(t *testing.T) {
	const key = "modules.books.scheduler.schedules.label_refinement"
	f := newFake()
	e, _ := loggedEngine(f)
	n := 0
	for _, p := range e.rows {
		if p.kind == kindKey && strings.HasPrefix(p.target.Convert, "schedule-") {
			n++
			v := map[string]any{"enabled": true, "every": "24h", "priority": 95}
			if p.target.Window != "" {
				v["window"], v["order"] = p.target.Window, 7
			}
			f.vals[coreconfig.Path(p.target.Path)] = mustMarshal(v)
		}
	}
	if _, ok := f.vals[key]; n < 10 || !ok {
		t.Fatalf("%d schedule rows, label_refinement among them: %v", n, ok)
	}
	e, logs := loggedEngine(f)
	if err := e.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if errs := logs.lines("ERROR"); len(errs) != 0 {
		t.Errorf("errors logged: %v", errs)
	}
	if got := e.Snapshot().Scheduled.LabelRefinement; !got.Enabled || got.Interval != 1440 {
		t.Errorf("read %+v, want enabled every 1440 minutes", got)
	}
	if _, err := e.Update(t.Context(), config.Actor{}, config.Update{Set: map[string]json.RawMessage{"scheduled.label_refinement": json.RawMessage(`{"enabled":true,"interval":720,"on_startup":false}`)}}); err != nil {
		t.Fatal(err)
	}
	var s struct {
		Every    string `json:"every"`
		Priority int    `json:"priority"`
	}
	if err := json.Unmarshal(f.vals[key], &s); err != nil || s.Every != "12h" || s.Priority != 95 {
		t.Errorf("stored %s (%v), want every 12h and priority 95", f.vals[key], err)
	}
}

// TestEngine_ClockScheduleIsNoError: a schedule saved with a cron line or a time
// of day has no HEAD form, and core's scheduler runs it from the canonical value.
// It is listed by Unrepresentable and logged once as information, not as an
// error on every start.
func TestEngine_ClockScheduleIsNoError(t *testing.T) {
	for name, v := range map[string]string{
		"cron":     `{"enabled":true,"cron":"30 0,6,12,18 * * *"}`,
		"daily_at": `{"enabled":true,"daily_at":"02:00"}`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake()
			f.vals["modules.books.scheduler.schedules.asin_backfill"] = json.RawMessage(v)
			e, logs := loggedEngine(f)
			if err := e.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			if u := e.Unrepresentable(); !slices.Equal(u, []string{"scheduled.asin_backfill"}) {
				t.Errorf("Unrepresentable = %v", u)
			}
			if errs := logs.lines("ERROR"); len(errs) != 0 {
				t.Errorf("errors logged: %v", errs)
			}
			if info := logs.lines("INFO"); len(info) != 1 || !strings.Contains(info[0], "scheduled.asin_backfill") {
				t.Errorf("information logged = %v, want one line naming scheduled.asin_backfill", info)
			}
		})
	}
}
