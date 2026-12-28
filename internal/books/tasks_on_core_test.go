// file: internal/books/tasks_on_core_test.go
// guid: 4a9d2e7c-6b31-4f58-8c04-1e7b5d3a9f62

package books

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart/taskstarttest"
	"github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/mediacore/tasks"
)

// TestStartOnCore_MapsTheDefAndTheMode: the forward starts the kind M4 maps
// the def to, turns HEAD's dry_run and apply params into the start's mode and
// strips them (every native kind refuses them), keeps the other params, and
// refuses a retired def.
func TestStartOnCore_MapsTheDefAndTheMode(t *testing.T) {
	rec := &taskstarttest.Client{Ref: tasks.RunRef{ID: "run-oracle"}}
	fwd := startOnCore(rec.Provider())
	for _, tc := range []struct {
		name, def, params string
		kind              tasks.Kind
		mode              tasks.ModeRequest
		sent              string
	}{
		{"live by default", "maintenance.user-merge", `{"action":"apply"}`, "books.maintenance.user-merge", tasks.ModeRequestLive, `{"action":"apply"}`},
		{"dry_run false is live", "maintenance.user-merge", `{"dry_run":false,"action":"apply"}`, "books.maintenance.user-merge", tasks.ModeRequestLive, `{"action":"apply"}`},
		{"dry_run true is a preview", "maintenance.user-merge", `{"dryRun":true}`, "books.maintenance.user-merge", tasks.ModeRequestPreview, `{}`},
		{"apply false is a preview", "dedup.full-scan", `{"apply":false,"limit":3}`, "books.dedup.full-scan", tasks.ModeRequestPreview, `{"limit":3}`},
		{"apply true is live", "dedup.full-scan", `{"Apply":true}`, "books.dedup.full-scan", tasks.ModeRequestLive, `{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, err := fwd(context.Background(), tc.def, json.RawMessage(tc.params), registry.EnqueueOptions{})
			if err != nil || id != "run-oracle" {
				t.Fatalf("forward = %q, %v", id, err)
			}
			got := rec.Starts()[len(rec.Starts())-1]
			if got.Kind != tc.kind || got.Req.Mode != tc.mode || string(got.Req.Params) != tc.sent || got.Req.Trigger != tasks.TriggerManual {
				t.Errorf("started %s mode %v params %s trigger %s; want %s mode %v params %s trigger manual",
					got.Kind, got.Req.Mode, got.Req.Params, got.Req.Trigger, tc.kind, tc.mode, tc.sent)
			}
		})
	}
	if _, err := fwd(context.Background(), "operations.backfill-legacy-status", json.RawMessage(`{}`), registry.EnqueueOptions{}); !errors.Is(err, errRetiredDef) {
		t.Errorf("a retired def = %v, want errRetiredDef", err)
	}
	for _, id := range []string{"itunes.import", "maintenance.itunes-heal", "repairs.plan", "repairs.apply"} {
		if _, err := fwd(context.Background(), id, json.RawMessage(`{"fixer_id":"stale-itunes-path"}`), registry.EnqueueOptions{}); !errors.Is(err, errRetiredDef) {
			t.Errorf("%s: got %v, want errRetiredDef", id, err)
		}
	}
	if _, err := startOnCore(func() tasks.Client { return nil })(context.Background(), "dedup.full-scan", nil, registry.EnqueueOptions{}); !errors.Is(err, taskstart.ErrNoClient) {
		t.Errorf("no client = %v, want taskstart.ErrNoClient", err)
	}
}
