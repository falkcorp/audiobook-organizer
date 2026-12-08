// file: internal/books/activity_mirror_boot_test.go
// version: 1.0.0
// guid: aca9a5fa-c43e-4201-959e-ac58b4e36f69
// last-edited: 2026-12-07

package books

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// TestActivityMirror_CoreRunLinesReachTheActivityLog: under the tasks flip
// the Activity Log copies core runs' log lines (05-events §5E.13), as HEAD's
// registry mirror copied v2 runs' before the flip deleted it. The boot's own
// on-start runs log, so within the boot an operation entry appears whose type
// is a books kind, whose def: tag names it, and whose operation ID is the
// core run's ID.
func TestActivityMirror_CoreRunLinesReachTheActivityLog(t *testing.T) {
	r := runComposed(t)
	svc := r.srv.ActivityService()
	if svc == nil {
		t.Fatal("the composed server built no activity service")
	}
	deadline := time.Now().Add(90 * time.Second)
	for {
		entries, _, err := svc.Query(context.Background(), database.ActivityFilter{Tags: []string{"operation"}, Limit: 500})
		if err != nil {
			t.Fatalf("query the Activity Log: %v", err)
		}
		for _, e := range entries {
			if !strings.HasPrefix(e.Type, "books.") || e.OperationID == "" {
				continue
			}
			if !slices.Contains(e.Tags, "def:"+e.Type) || !slices.Contains(e.Tags, "plugin:books") {
				t.Fatalf("mirrored entry %q has tags %v; want def:%s and plugin:books", e.Summary, e.Tags, e.Type)
			}
			if e.Details["def_id"] != e.Type {
				t.Fatalf("mirrored entry %q has details.def_id %v; want %s", e.Summary, e.Details["def_id"], e.Type)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no core run's log line reached the Activity Log within the boot (%d operation entries)", len(entries))
		}
		time.Sleep(500 * time.Millisecond)
	}
}
