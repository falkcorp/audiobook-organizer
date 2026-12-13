// file: internal/server/server_lifecycle_boot_ops_test.go
// guid: 5b9e2a74-1c6d-4f38-8a07-3d4e6f2b9c18

package server

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"

	"github.com/falkcorp/audiobook-organizer/internal/activity"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/remux"
)

type p6Enqueued struct {
	id     string
	params string
}

func p6Recorder(fail map[string]bool) (*[]p6Enqueued, func(context.Context, string, any) (string, error)) {
	var got []p6Enqueued
	return &got, func(_ context.Context, id string, params any) (string, error) {
		b, err := json.Marshal(params)
		if err != nil {
			return "", err
		}
		got = append(got, p6Enqueued{id: id, params: string(b)})
		if fail[id] {
			return "", errors.New("synthetic enqueue failure")
		}
		return "op-" + id, nil
	}
}

// TestStartBackfills_EnqueuesBootOps: boot enqueues each converted op with the
// params that give it the old goroutine's behaviour. A bare &Server{} panics
// in startBackfills, so the helper it calls is tested directly.
func TestStartBackfills_EnqueuesBootOps(t *testing.T) {
	got, enqueue := p6Recorder(nil)
	enqueueBootOps(context.Background(), enqueue, bootOpChecks{})

	want := []p6Enqueued{
		{id: "maintenance.external-id-backfill", params: `{"if_needed":true}`},
		{id: "maintenance.movement-atom-cleanup", params: `{}`},
		{id: "maintenance.malformed-m4b-remux", params: `{}`},
		{id: "maintenance.malformed-m4b-transcode", params: `{"quarantine_after":true}`},
		// 04-P7: every boot, unconditionally (a rollback leaves rows the
		// sentinel cannot see); without ensure the op would only preview.
		{id: "maintenance.opchange-book-index-rebuild", params: `{"ensure":true}`},
		// 04-P6 part 2: the sentinel-gated build, not the forced rebuild; and
		// the reconcile mode, not the full backfill (which would be a
		// whole-table pass on every boot).
		{id: "maintenance.book-atpath-index-backfill", params: `{"if_needed":true}`},
		// Every boot, like the opchange ensure; without ensure it would only preview.
		{id: "maintenance.book-hash-index-repair", params: `{"ensure":true}`},
		{id: "maintenance.activity-filter-index-backfill", params: `{"reconcile":true}`},
	}
	if len(*got) != len(want) {
		t.Fatalf("enqueued %v, want %v", *got, want)
	}
	for i := range want {
		if (*got)[i] != want[i] {
			t.Errorf("enqueue %d = %+v, want %+v", i, (*got)[i], want[i])
		}
	}
}

// Owner decision 2026-10-15: when the activity filter-index sentinel is unset
// (never built, or withdrawn by a reconcile that failed after it found a gap)
// boot enqueues the full backfill, not the reconcile, which would return at
// once and leave filters on the budgeted scan until an operator ran the op.
func TestEnqueueBootOps_ActivityFullBackfillWhenTheIndexesAreIncomplete(t *testing.T) {
	const id = "maintenance.activity-filter-index-backfill"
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
			got, enqueue := p6Recorder(nil)
			enqueueBootOps(context.Background(), enqueue, bootOpChecks{filterIndexDone: tc.done})
			for _, e := range *got {
				if e.id == id {
					if e.params != tc.want {
						t.Fatalf("%s params = %s, want %s", id, e.params, tc.want)
					}
					return
				}
			}
			t.Fatalf("%s was not enqueued: %v", id, *got)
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

// A failed enqueue is logged and the remaining ops are still enqueued.
func TestEnqueueBootOps_ContinuesPastAFailure(t *testing.T) {
	got, enqueue := p6Recorder(map[string]bool{"maintenance.external-id-backfill": true})
	enqueueBootOps(context.Background(), enqueue, bootOpChecks{})
	if len(*got) != len(bootOps) {
		t.Fatalf("attempted %d enqueues, want all %d after one failure", len(*got), len(bootOps))
	}
}

// Shutdown before startBackfills reaches the enqueue enqueues nothing.
func TestEnqueueBootOps_StopsOnCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	got, enqueue := p6Recorder(nil)
	enqueueBootOps(ctx, enqueue, bootOpChecks{})
	if len(*got) != 0 {
		t.Fatalf("enqueued %v on a cancelled context, want none", *got)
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
			t.Errorf("server_lifecycle.go still starts the %q goroutine; it is enqueued as an op now", name)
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
	// startBackfills builds a Server's checks inline (a bare Server cannot run
	// it), so pin that it feeds the activity filter-index check to
	// enqueueBootOps; without it boot silently keeps the reconcile on an
	// unbuilt index.
	if !strings.Contains(string(src), "checks.filterIndexDone = s.activityFilterIndexDoneCheck()") {
		t.Error("startBackfills no longer wires checks.filterIndexDone, so boot would never enqueue the full activity backfill")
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

// Owner decision 2026-10-15: while an interrupted transcode waits for an
// operator (interrupted_ask), boot does not enqueue another one. No row, or a
// row in any other (terminal) status, enqueues as before. Real Pebble store,
// resolved through the same capability startBackfills uses.
func TestEnqueueBootOps_SkipsTranscodeWhileInterruptedAsk(t *testing.T) {
	const transcode = "maintenance.malformed-m4b-transcode"
	for _, tc := range []struct {
		name       string
		status     string // "" = no row
		wantQueued bool
	}{
		{name: "no row", wantQueued: true},
		{name: "terminal row", status: "canceled", wantQueued: true},
		{name: "interrupted_ask row", status: "interrupted_ask", wantQueued: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := database.NewPebbleStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			if tc.status != "" {
				if err := store.InsertOperationV2(database.OperationV2Row{ID: "op-prev", DefID: transcode, Status: "running"}); err != nil {
					t.Fatal(err)
				}
				if err := store.UpdateOperationV2Status("op-prev", tc.status, nil, nil, nil); err != nil {
					t.Fatal(err)
				}
			}
			l, ok := database.AsCapability[opStatusLookup](store)
			if !ok {
				t.Fatal("PebbleStore must satisfy opStatusLookup")
			}
			got, enqueue := p6Recorder(nil)
			enqueueBootOps(context.Background(), enqueue, bootOpChecks{hasStatus: l.HasOperationV2WithStatus})
			queued := false
			for _, e := range *got {
				queued = queued || e.id == transcode
			}
			if queued != tc.wantQueued {
				t.Errorf("transcode enqueued = %t, want %t", queued, tc.wantQueued)
			}
			if want := len(bootOps) - 1; len(*got) < want {
				t.Errorf("enqueued %d ops, want at least the other %d", len(*got), want)
			}
		})
	}
}

// A lookup error fails open: the transcode is still enqueued.
func TestEnqueueBootOps_LookupErrorFailsOpen(t *testing.T) {
	got, enqueue := p6Recorder(nil)
	enqueueBootOps(context.Background(), enqueue, bootOpChecks{hasStatus: func(string, string) (bool, error) {
		return false, errors.New("synthetic lookup failure")
	}})
	if len(*got) != len(bootOps) {
		t.Fatalf("enqueued %d ops, want all %d", len(*got), len(bootOps))
	}
}

// Owner decision 2026-10-15 (SF-2): with both of the transcode's done flags
// set (remux.TranscodeKey and the quarantine's), boot does not enqueue it; with
// either one missing it does. The other three ops are unaffected.
func TestEnqueueBootOps_SkipsTranscodeWhenBothDoneFlagsSet(t *testing.T) {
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
			got, enqueue := p6Recorder(nil)
			enqueueBootOps(context.Background(), enqueue, bootOpChecks{settingTrue: func(k string) bool { return tc.set[k] }})
			queued := false
			for _, e := range *got {
				queued = queued || e.id == transcode
			}
			if queued != tc.wantQueued {
				t.Errorf("transcode enqueued = %t, want %t", queued, tc.wantQueued)
			}
			if want := len(bootOps) - 1; len(*got) < want {
				t.Errorf("enqueued %d ops, want at least the other %d", len(*got), want)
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
