// file: internal/plugins/maintenance/itunes_regroup_added_at_test.go
// version: 1.0.0
// guid: 2d9f6b38-4e1c-4a75-b8d2-7c0e5a3f9b61
// last-edited: 2026-12-03

package maintenance

import (
	"context"
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	itunesservice "github.com/falkcorp/audiobook-organizer/internal/itunes/service"
)

// A fresh book the regroup creates for a group that has no free holder is
// made of files the user added with the book it takes them from: it lists as
// added when that book was, not on the day of the regroup.
func TestITunesRegroupApply_FreshBookKeepsItsSourcesDateAdded(t *testing.T) {
	s := regroupStore(t)
	b := seedBook(t, s, "Batman: Hush")
	for _, pid := range []string{"p1", "p2", "q1", "q2"} {
		seedFilePID(t, s, b, pid)
	}
	added := time.Date(2023, 5, 1, 8, 0, 0, 0, time.UTC)
	if _, err := s.ModifyBook(b, func(x *database.Book) error { x.AddedAt = &added; return nil }); err != nil {
		t.Fatal(err)
	}

	p := &Plugin{}
	rep := &fakeReporter{}
	groups := []itunesservice.HealGroup{
		{Title: "Batman: Hush", PIDs: []string{"p1", "p2"}},
		{Title: "Batman: Silence", PIDs: []string{"q1", "q2"}},
	}
	snap, err := buildRegroupSnapshot(context.Background(), s, rgRoot, t6g5RgReporter(context.Background(), rep))
	if err != nil {
		t.Fatalf("buildRegroupSnapshot: %v", err)
	}
	plan := itunesservice.PlanRegroup(groups, snap)
	if plan.FreshBooks != 1 {
		t.Fatalf("plan fresh=%d, want 1 (the second group has no free holder)", plan.FreshBooks)
	}
	if _, err := t6g5ApplyRegroupPlan(context.Background(), s, plan, rgRoot, t6g5RgReporter(context.Background(), rep), p.t6g5RegroupUserStateFor); err != nil {
		t.Fatalf("t6g5ApplyRegroupPlan: %v", err)
	}

	freshID, err := s.GetBookByExternalID("itunes", "q1")
	if err != nil || freshID == "" || freshID == b {
		t.Fatalf("q1 owner = %q, %v; want a fresh book", freshID, err)
	}
	fresh, err := s.GetBookByID(freshID)
	if err != nil || fresh == nil {
		t.Fatalf("read fresh book: %v", err)
	}
	if fresh.AddedAt == nil || !fresh.AddedAt.Equal(added) {
		t.Fatalf("fresh book AddedAt = %v, want its source's %v", fresh.AddedAt, added)
	}
	if fresh.CreatedAt == nil || !fresh.CreatedAt.After(added) {
		t.Fatalf("fresh book created_at = %v, want its own (the regroup's)", fresh.CreatedAt)
	}
}
