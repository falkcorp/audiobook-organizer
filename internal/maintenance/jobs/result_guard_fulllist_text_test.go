// file: internal/maintenance/jobs/result_guard_fulllist_text_test.go
// version: 0.1.0
// guid: 4b9d7e21-6c30-4f58-a1e2-0d5c8f3a7b96
// last-edited: 2026-11-28

package jobs

import (
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger/logtest"
)

// The fullList strings print only when the Result did not fit, so every claim
// in them is a claim about a run over that many failures. The size cells quote
// the constants back to themselves (requireTooLarge), which cannot notice the
// text changing, so these cells pin the sentences by literal.

func requireFullListStates(t *testing.T, name, text string, mustContain, mustNot []string) {
	t.Helper()
	for _, want := range mustContain {
		require.Contains(t, text, want, "%s must say: %s", name, want)
	}
	for _, bad := range mustNot {
		require.NotContains(t, text, bad, "%s must not say: %s", name, bad)
	}
}

// A re-run over the same failures trips the same guard, so neither string may
// promise that a re-run lists the failures again.
func TestFullListText_ReRunPromiseIsConditional(t *testing.T) {
	requireFullListStates(t, "backfillPointerFullList", backfillPointerFullList,
		[]string{
			"only once their number has fallen below what a Result can hold",
			"a re-run over the same failures fails the same way",
			"per-journal lines are the only list",
		},
		[]string{"is listed again by running the job again", "lists it again"})
	requireFullListStates(t, "bdiFullList", bdiFullList,
		[]string{
			"only once the number of failed and protected files has fallen below what a Result can hold",
			"a re-run over the same files fails the same way",
			"per-file log lines are the only list",
		},
		[]string{"lists it again", "found only through the Result or the log line"})
}

// max_books slices the head of the deluge_hash-ordered pending list, and a
// failed or protected file stays pending, so it stays in that head.
func TestFullListText_BdiStatesMaxBooksHead(t *testing.T) {
	requireFullListStates(t, "bdiFullList", bdiFullList,
		[]string{
			"max_books set looks only at the first max_books pending files in deluge_hash order",
			"they stay in that head and a max_books run never reaches the files after it",
		}, nil)
}

// The hydrate-failure line is a bare slog line; the fullList string tells the
// operator to look for subsystem bulk-deluge-import, so the line carries it.
func TestBulkDelugeImportJob_HydrateFailureLineCarriesSubsystem(t *testing.T) {
	_, full := bdiFixture(t)
	buf := logtest.Capture(t, slog.LevelWarn)
	runBDI(t, full, func(string, string) (*database.BookFile, error) {
		return nil, errors.New("pebble: get f1: io error")
	})
	lines := buf.Lines("hydrate failed")
	require.Len(t, lines, 1, "got:\n%s", buf.String())
	require.True(t, strings.Contains(lines[0], "subsystem=bulk-deluge-import"), "the line the string points at must carry the subsystem: %s", lines[0])
}
