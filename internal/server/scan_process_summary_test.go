// file: internal/server/scan_process_summary_test.go
// guid: 8b17e5c3-4d29-4a06-b8f4-7c91d02e6a53

package server

import (
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/scanner"
	"github.com/stretchr/testify/require"
)

// The files of a test are always new; the wait for them is tested in scanner.
func init() { scanner.SetArrivalQuietForTesting(0) }

func TestScanProcessRunSummaryNamesFoldersStillArriving(t *testing.T) {
	r := scanProcessResult{"files": 4, "folders_done": 0, "folders_still_arriving": 1}
	require.Equal(t, "0 books saved (0 new) from 4 files in 0 folders, 1 folders left for later, their files are still arriving", r.RunSummary())
}

// The batch line is built from the keys runPending writes. It read two keys
// nothing filled, and printed "0 new books, 0 updated" for every batch.
func TestScanProcessRunSummaryReportsSavedBooks(t *testing.T) {
	r := scanProcessResult{
		"books_saved": 5, "books_created": 2, "files": 9, "folders_done": 3,
		"folders_failed": 0, "files_left_after": 4,
	}
	require.Equal(t, "5 books saved (2 new) from 9 files in 3 folders, 4 files left in the queue", r.RunSummary())
}

// New files held back beside a trashed book are named apart from the trashed
// book's own files, and several batches of a run add up.
func TestScanProcessRunSummaryNamesFilesHeldBack(t *testing.T) {
	r := scanProcessResult{"books_saved": 1, "books_created": 1, "files": 9, "folders_done": 3}
	addLeftAlone(r, scanner.LeftAlone{Files: 4, NewHeld: 2, Held: []string{"/a", "/b"}})
	addLeftAlone(r, scanner.LeftAlone{Files: 1, ChangedHeld: 1, Held: []string{"/c"}})
	require.Equal(t, "1 books saved (1 new) from 9 files in 3 folders, 2 new files held back beside a trashed book (paths in the log), "+
		"1 changed files of trashed books held back (paths in the log), 5 files left alone, they belong to trashed books", r.RunSummary())
	require.Equal(t, []string{"/a", "/b", "/c"}, r["held_back_sample"])
}

func TestScanProcessRunSummaryNamesRepeats(t *testing.T) {
	r := scanProcessResult{"books_saved": 1, "files": 9, "folders_done": 3}
	addLeftAlone(r, scanner.LeftAlone{Repeats: 3, Lookalikes: 2, Copies: 1})
	require.Contains(t, r.RunSummary(), "2 new files held back, they look like files their books have (paths in the log), "+
		"3 files not added, their books have them already, 1 copies of books stored elsewhere left alone")
}

func TestScanProcessRunSummaryNamesBooksNotImported(t *testing.T) {
	r := scanProcessResult{"books_saved": 1, "files": 9, "folders_done": 3}
	addLeftAlone(r, scanner.LeftAlone{CopyBooks: 7, HiddenBooks: 3, TrashedBooks: 2, AlikeBooks: 1})
	require.Contains(t, r.RunSummary(), "1 new books held back, they look like books the library has (paths in the log), "+
		"3 new books held back, only hidden books have their audio (paths in the log), "+
		"2 new books held back, only trashed books have their audio (paths in the log), 7 copies of books the library has not imported")
}
