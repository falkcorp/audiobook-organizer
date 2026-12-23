// file: internal/server/scan_process_summary_test.go
// guid: 8b17e5c3-4d29-4a06-b8f4-7c91d02e6a53

package server

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// The batch line is built from the keys runPending writes. It read two keys
// nothing filled, and printed "0 new books, 0 updated" for every batch.
func TestScanProcessRunSummaryReportsSavedBooks(t *testing.T) {
	r := scanProcessResult{
		"books_saved": 5, "books_created": 2, "files": 9, "folders_done": 3,
		"folders_failed": 0, "files_left_after": 4,
	}
	require.Equal(t, "5 books saved (2 new) from 9 files in 3 folders, 4 files left in the queue", r.RunSummary())
}
