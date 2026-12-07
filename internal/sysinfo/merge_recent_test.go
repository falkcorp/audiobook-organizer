// file: internal/sysinfo/merge_recent_test.go
// version: 1.0.0
// guid: a24f2688-0882-4ccb-95c1-f8bd16a9a0d3
// last-edited: 2026-12-07

package sysinfo

import (
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// Core runs join the v2 window newest first, capped at the panel's size, with
// no result served.
func TestMergeRecent_JoinsCoreRunsNewestFirst(t *testing.T) {
	now := time.Now()
	res := "secret"
	var v2 []database.Operation
	for i := 0; i < 4; i++ {
		v2 = append(v2, database.Operation{ID: "v2", CreatedAt: now.Add(-time.Duration(10+i) * time.Hour)})
	}
	core := []database.Operation{{ID: "c1", CreatedAt: now, ResultData: &res}, {ID: "c2", CreatedAt: now.Add(-time.Hour)}}
	got := MergeRecent(v2, core)
	if len(got) != RecentOperationsShown {
		t.Fatalf("len = %d, want %d", len(got), RecentOperationsShown)
	}
	if got[0].ID != "c1" || got[1].ID != "c2" || got[2].ID != "v2" {
		t.Fatalf("order = %s %s %s", got[0].ID, got[1].ID, got[2].ID)
	}
	if got[0].ResultData != nil {
		t.Fatal("a core run's result is served")
	}
}
