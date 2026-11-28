// file: internal/books/candidate_results_claim_test.go
// version: 0.1.0
// guid: 2d9f6a18-c4b7-4e03-91a5-7b3e0d8c5f42
// last-edited: 2026-11-28

package books

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/books/cutover/m4"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/mediacore/storage"
)

// TestCandidateResults_ClaimUnderTasksFlip (F5-18): on a store opened with the
// tasks flip's claims, the new metadata_candidate_result: family is a
// read-write books claim, and the retired op_result: family refuses a write
// with the claim's mode. This is the pair of facts the family exists for: a
// candidate-fetch run's per-book rows cannot be written under op_result: once
// M4 retires it, and can be written here.
//
// ExpectClaimViolations: the cell makes the refused write on purpose; without
// it the test binary's claim guard panics when the store closes.
func TestCandidateResults_ClaimUnderTasksFlip(t *testing.T) {
	t.Cleanup(SetTasksFlipForTest(true))
	require.True(t, slices.Contains(m4.SourcePrefixes(), "op_result:"),
		"M4 no longer drains op_result:, so this cell's premise (the flip retires it) is gone")

	o := StandaloneOptions(database.StandaloneOptions{ExpectClaimViolations: true})
	s, err := database.OpenStandalone(filepath.Join(t.TempDir(), "db"), o)
	require.NoError(t, err)
	t.Cleanup(func() { s.Close() })

	row := &database.OperationResult{OperationID: "run-gotham", BookID: "book-1", Status: "matched", ResultJSON: `{"title":"Batman: Year One"}`}
	require.NoError(t, s.PutCandidateResult(row), "the books-owned family must stay writable under the tasks flip")
	got, err := s.GetCandidateResults("run-gotham")
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "book-1", got[0].BookID)

	err = s.CreateOperationResult(&database.OperationResult{OperationID: "run-gotham", BookID: "book-2", Status: "matched"})
	require.Error(t, err, "op_result: is retired by the tasks flip: a write must be refused")
	assert.ErrorIs(t, err, storage.ErrClaimMode)
	t.Logf("CreateOperationResult under the tasks flip: %v", err)
	back, err := s.GetOperationResults("run-gotham")
	require.NoError(t, err, "reads of a retired claim stay allowed")
	assert.Empty(t, back, "the refused write left no row")
}
