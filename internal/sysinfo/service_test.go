// file: internal/sysinfo/service_test.go
// guid: g7h8i9j0-k1l2-m3n4-o5p6-q7r8s9t0u1v2

package sysinfo

import (
	"strconv"
	"testing"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

func TestSystemService_CollectSystemStatus_Success(t *testing.T) {
	roots.InstallForTest(t)
	mockDB := &database.MockStore{}
	service := NewSystemService(mockDB, "test", nil)

	status, err := service.CollectSystemStatus()

	if err != nil {
		t.Errorf("expected no error, got %v", err)
	}
	if status == nil {
		t.Error("expected status, got nil")
	}
}

func TestSystemService_FilterLogsBySearch_Match(t *testing.T) {
	service := NewSystemService(&database.MockStore{}, "test", nil)

	logs := []database.OperationLog{
		{
			Message: "Scanning folder /library",
		},
	}

	filtered := service.FilterLogsBySearch(logs, "Scanning")

	if len(filtered) != 1 {
		t.Errorf("expected 1 result, got %d", len(filtered))
	}
}

func TestSystemService_FilterLogsBySearch_NoMatch(t *testing.T) {
	service := NewSystemService(&database.MockStore{}, "test", nil)

	logs := []database.OperationLog{
		{
			Message: "Scanning folder",
		},
	}

	filtered := service.FilterLogsBySearch(logs, "Organizing")

	if len(filtered) != 0 {
		t.Errorf("expected 0 results, got %d", len(filtered))
	}
}

func TestSystemService_PaginateLogs_Success(t *testing.T) {
	service := NewSystemService(&database.MockStore{}, "test", nil)

	logs := make([]database.OperationLog, 100)
	for i := range 100 {
		logs[i] = database.OperationLog{Message: "Log"}
	}

	paginated := service.PaginateLogs(logs, 1, 20)

	if len(paginated) != 20 {
		t.Errorf("expected 20 logs, got %d", len(paginated))
	}
}

// RecentOperations serves the newest runs, at most the panel's size, without
// their results, and never nil.
func TestRecentOperations(t *testing.T) {
	now, res := time.Now(), "secret"
	var runs []database.Operation
	for i := range 8 {
		runs = append(runs, database.Operation{ID: "op-" + strconv.Itoa(i), CreatedAt: now.Add(time.Duration(i) * time.Minute), ResultData: &res})
	}
	got := RecentOperations(runs)
	if len(got) != RecentOperationsShown {
		t.Fatalf("a full list is %d rows, got %d", RecentOperationsShown, len(got))
	}
	if got[0].ID != "op-7" || got[4].ID != "op-3" {
		t.Errorf("not newest first: %+v", got)
	}
	for _, op := range got {
		if op.ResultData != nil {
			t.Errorf("%s serves result_data", op.ID)
		}
	}
	if runs[7].ResultData == nil {
		t.Error("the caller's runs were changed")
	}
	if got := RecentOperations(nil); got == nil || len(got) != 0 {
		t.Errorf("no runs serve an empty, non-nil list, got %+v", got)
	}
}
