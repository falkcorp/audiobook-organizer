// file: internal/server/server_lifecycle_boot_ops_test.go
// guid: 5b9e2a74-1c6d-4f38-8a07-3d4e6f2b9c18

package server

import (
	"os"
	"strings"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"

	"github.com/falkcorp/audiobook-organizer/internal/activity"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/remux"
)

// Every boot starts each boot job with the params that give it the boot
// behaviour, not the operator's forced variant.
func TestBootStartOf_ParamsOfEachBootJob(t *testing.T) {
	want := []struct{ id, params string }{
		{"maintenance.external-id-backfill", `{"if_needed":true}`},
		{"maintenance.movement-atom-cleanup", `{}`},
		{"maintenance.malformed-m4b-remux", `{}`},
		{"maintenance.malformed-m4b-transcode", `{"quarantine_after":true}`},
		// 04-P7: every boot, unconditionally (a rollback leaves rows the
		// sentinel cannot see); without ensure the job would only preview.
		{"maintenance.opchange-book-index-rebuild", `{"ensure":true}`},
		// 04-P6 part 2: the sentinel-gated build, not the forced rebuild; and
		// the reconcile mode, not the full backfill (which would be a
		// whole-table pass on every boot).
		{"maintenance.book-atpath-index-backfill", `{"if_needed":true}`},
		// Every boot, like the opchange ensure; without ensure it would only preview.
		{"maintenance.book-hash-index-repair", `{"ensure":true}`},
		{"maintenance.activity-filter-index-backfill", `{"reconcile":true}`},
	}
	ids := BootOpDefIDs()
	if len(ids) != len(want) {
		t.Fatalf("boot jobs %v, want %v", ids, want)
	}
	for i, w := range want {
		params, start := bootStartOf(w.id, bootOpChecks{})
		if got := bootParamsJSON(params); ids[i] != w.id || !start || got != w.params {
			t.Errorf("boot job %d = %s start=%t params %s, want %+v", i, ids[i], start, got, w)
		}
	}
	if _, start := bootStartOf("maintenance.no-such-job", bootOpChecks{}); start {
		t.Error("an unknown job was started")
	}
}

// Owner decision 2026-10-15: when the activity filter-index sentinel is unset
// (never built, or withdrawn by a reconcile that failed after it found a gap)
// boot starts the full backfill, not the reconcile, which would return at
// once and leave filters on the budgeted scan until an operator ran the job.
func TestBootStartOf_ActivityFullBackfillWhenTheIndexesAreIncomplete(t *testing.T) {
	yes, no := func() bool { return true }, func() bool { return false }
	for _, tc := range []struct {
		name string
		done func() bool
		want string
	}{
		{"unknown keeps the reconcile", nil, `{"reconcile":true}`},
		{"complete runs the reconcile", yes, `{"reconcile":true}`},
		{"incomplete runs the full backfill", no, `{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			params, start := bootStartOf("maintenance.activity-filter-index-backfill", bootOpChecks{filterIndexDone: tc.done})
			if got := bootParamsJSON(params); !start || got != tc.want {
				t.Fatalf("start=%t params = %s, want %s", start, got, tc.want)
			}
		})
	}
}

// The check is wired to the real store: a fresh Pebble activity store has no
// sentinel, a completed one does, and a server with no activity service has
// no answer (so the reconcile stays).
func TestActivityFilterIndexDoneCheck_ReadsTheStoresSentinel(t *testing.T) {
	if (&Server{}).activityFilterIndexDoneCheck() != nil {
		t.Fatal("no activity service must give no check")
	}
	db, err := pebble.Open("test.pebble", &pebble.Options{FS: vfs.NewMem()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store := database.NewPebbleActivityStore(database.NewGatedDB(db))
	s := &Server{activityService: activity.NewService(store)}
	check := s.activityFilterIndexDoneCheck()
	if check == nil {
		t.Fatal("a Pebble activity store must give a check")
	}
	if check() {
		t.Fatal("a fresh store has no sentinel")
	}
	params, _ := activityFilterIndexBootParams(bootOpChecks{filterIndexDone: check})
	if len(params) != 0 {
		t.Fatalf("incomplete indexes: params = %v, want the full backfill {}", params)
	}
	if err := store.MarkFilterIndexBackfillDone(); err != nil {
		t.Fatal(err)
	}
	if !check() {
		t.Fatal("the check must see the sentinel once it is set")
	}
	params, _ = activityFilterIndexBootParams(bootOpChecks{filterIndexDone: check})
	if params["reconcile"] != true {
		t.Fatalf("complete indexes: params = %v, want the reconcile", params)
	}
}

// TestStartBackfills_NoBootGoroutineForConvertedOps: the converted work no
// longer runs as a bgWG goroutine (it would then run twice per boot). Reads
// the source from the package directory (os.Getwd: CI builds with -trimpath).
func TestStartBackfills_NoBootGoroutineForConvertedOps(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	src, err := os.ReadFile(wd + "/server_lifecycle.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"external-id-backfill", "strip-movement-atoms", "remux-malformed-m4b", "transcode+quarantine", "opchange-index-backfill", "book-atpath-backfill"} {
		if strings.Contains(string(src), `bgWG.Go("`+name+`"`) {
			t.Errorf("server_lifecycle.go still starts the %q goroutine; books' schedules start it as a job now", name)
		}
	}
	if !strings.Contains(string(src), `bgWG.Go("versiongroup-backfill"`) {
		t.Error(`server_lifecycle.go lost the "versiongroup-backfill" goroutine, which 04-P6 keeps`)
	}
	// The F7-09 flip deleted HEAD's search backfill: core's index engine
	// rebuilds and reconciles books' index, so a boot goroutine would be a
	// second writer.
	if strings.Contains(string(src), `bgWG.Go("build-search-index"`) {
		t.Error(`server_lifecycle.go starts the "build-search-index" goroutine again; core's index engine builds books' index`)
	}
	// bootStart builds a Server's checks inline, so pin that it reads the
	// activity filter-index check; without it boot silently keeps the
	// reconcile on an unbuilt index.
	if !strings.Contains(string(src), "checks.filterIndexDone = s.activityFilterIndexDoneCheck()") {
		t.Error("bootStart no longer wires checks.filterIndexDone, so boot would never start the full activity backfill")
	}
	// The activity reconcile was started from the activity service's Build, not
	// from this file.
	act, err := os.ReadFile(wd + "/../activity/register.go")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(act), "reconcileFilterIndexAtBoot") {
		t.Error("internal/activity/register.go still starts reconcileFilterIndexAtBoot; it is enqueued as maintenance.activity-filter-index-backfill {reconcile:true} now")
	}
}

// Owner decision 2026-10-15 (SF-2): with both of the transcode's done flags
// set (remux.TranscodeKey and the quarantine's), boot does not start it; with
// either one missing it does.
func TestBootStartOf_SkipsTranscodeWhenBothDoneFlagsSet(t *testing.T) {
	const transcode = "maintenance.malformed-m4b-transcode"
	for _, tc := range []struct {
		name       string
		set        map[string]bool
		wantQueued bool
	}{
		{name: "both set", set: map[string]bool{remux.TranscodeKey: true, quarantineKnownBadKey: true}, wantQueued: false},
		{name: "transcode only", set: map[string]bool{remux.TranscodeKey: true}, wantQueued: true},
		{name: "quarantine only", set: map[string]bool{quarantineKnownBadKey: true}, wantQueued: true},
		{name: "neither", set: map[string]bool{}, wantQueued: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, start := bootStartOf(transcode, bootOpChecks{settingTrue: func(k string) bool { return tc.set[k] }})
			if start != tc.wantQueued {
				t.Errorf("transcode started = %t, want %t", start, tc.wantQueued)
			}
		})
	}
}

// The log line shows the params as the JSON the op receives, not the Go map
// syntax (an empty map printed as "map[]").
func TestBootParamsJSON(t *testing.T) {
	for _, tc := range []struct {
		in   map[string]any
		want string
	}{
		{map[string]any{}, `{}`},
		{map[string]any{"reconcile": true}, `{"reconcile":true}`},
	} {
		if got := bootParamsJSON(tc.in); got != tc.want {
			t.Errorf("bootParamsJSON(%v) = %s, want %s", tc.in, got, tc.want)
		}
	}
}
