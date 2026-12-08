// file: internal/books/boot_schedules_test.go
// version: 0.1.0
// guid: 0b7e5d2a-91c4-4f63-8a1e-6d2c9f4b7e15
// last-edited: 2026-12-06

package books

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/books/cutover/kindrename"
	"github.com/falkcorp/audiobook-organizer/internal/server"
)

// TestBootSchedules_MatchServerBootOps: one on-start schedule per boot op the
// server lists, in its order, each on the def's native kind.
func TestBootSchedules_MatchServerBootOps(t *testing.T) {
	ids := server.BootOpDefIDs()
	if len(ids) != len(bootScheduleDecls) {
		t.Fatalf("server lists %d boot ops, books schedules %d", len(ids), len(bootScheduleDecls))
	}
	for i, id := range ids {
		decl := bootScheduleDecls[i]
		if decl.defID != id {
			t.Errorf("boot schedule %d is %s, server's boot op %d is %s", i, decl.defID, i, id)
		}
		tgt, err := kindrename.Resolve(id)
		if err != nil || tgt.Kind != decl.kind {
			t.Errorf("%s: kind %s, kindrename gives %s (%v)", id, decl.kind, tgt.Kind, err)
		}
	}
}

// TestBootSchedules_GateAndParams: a boot schedule fires on start only when
// the server starts the op, takes the server's params, and the transcode is
// skipped while a run awaits a decision or when that cannot be told.
func TestBootSchedules_GateAndParams(t *testing.T) {
	started := map[string]bool{"maintenance.external-id-backfill": true, "maintenance.malformed-m4b-transcode": true}
	var awaiting bool
	var awaitErr error
	d := ScheduleDeps{
		BootStart: func(id string) (map[string]any, bool) {
			return map[string]any{"if_needed": true}, started[id]
		},
		AwaitingDecision: func(tasks.Kind) (bool, error) { return awaiting, awaitErr },
	}
	sched := NewSchedules(d)

	ext := sched("books.maintenance.external-id-backfill")
	if ext == nil || !ext.RunsOnStart() || !ext.HasStartGate() || !ext.StartOpen() {
		t.Fatalf("external-id-backfill: want an open on-start schedule, got %+v", ext)
	}
	raw, err := ext.ResolveParams()
	if err != nil {
		t.Fatal(err)
	}
	var p map[string]any
	if err := json.Unmarshal(raw, &p); err != nil || p["if_needed"] != true {
		t.Errorf("params = %s (%v), want the server's", raw, err)
	}
	if s := sched("books.maintenance.movement-atom-cleanup"); s == nil || s.StartOpen() {
		t.Error("movement-atom-cleanup: the server does not start it, the gate must read closed")
	}
	tr := sched("books.maintenance.malformed-m4b-transcode")
	if !tr.StartOpen() {
		t.Error("transcode: no run awaits a decision, the gate must read open")
	}
	awaiting = true
	if tr.StartOpen() {
		t.Error("transcode: a run awaits a decision, the gate must read closed")
	}
	awaiting, awaitErr = false, errors.New("store down")
	if tr.StartOpen() {
		t.Error("transcode: the check failed, the gate must read closed")
	}
	if s := NewSchedules(ScheduleDeps{})("books.maintenance.external-id-backfill"); s.StartOpen() {
		t.Error("with no BootStart hook nothing starts")
	}
}
