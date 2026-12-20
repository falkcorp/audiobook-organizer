// file: internal/externalids/backfill_resume_test.go
// guid: 46b22d21-5e8d-4eee-b965-7dd3679ed5f5

package externalids

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/walkresume"
)

// mappingCounts counts the mappings written per external ID. The mock appends
// without ignore-existing, so a book or track registered twice shows as 2.
func mappingCounts(m *MockBackfillStore) map[string]int {
	out := map[string]int{}
	for _, mm := range m.externalIDMaps {
		out[mm.ExternalID]++
	}
	return out
}

// A run that yields after its first book-pass checkpoint persists a book-ID
// cursor, and the resumed run starts at the next book: every book is mapped
// exactly once across the two legs, and only the finished leg sets the flag.
func TestBackfillExternalIDs_BookPassYieldsAndResumesAfterCursor(t *testing.T) {
	m := NewMockBackfillStore()
	const books = 3*backfillChunkSize + 500
	for i := range books {
		id := fmt.Sprintf("b%06d", i)
		pid := fmt.Sprintf("pid-%06d", i)
		m.books[id] = database.Book{ID: id, Title: id, ITunesPersistentID: &pid}
	}

	var states []walkresume.State
	first := walkresume.Run{
		Checkpoint: func(st walkresume.State) { states = append(states, st) },
		YieldDue:   func() bool { return true },
	}
	_, err := BackfillExternalIDsOnce(context.Background(), m, nil, walkresume.WithRun(first))
	require.ErrorIs(t, err, walkresume.ErrYield)
	require.Len(t, states, 1, "the yield stops the walk at the first checkpoint")
	require.Equal(t, phaseBooks, states[0].Phase)
	require.Equal(t, fmt.Sprintf("b%06d", backfillChunkSize-1), states[0].Cursor, "the cursor is the last book of the finished chunk")
	require.Equal(t, backfillChunkSize, states[0].Mappings)
	require.Len(t, m.externalIDMaps, backfillChunkSize)
	_, flagged := m.settings[ExternalIDBackfillDoneKey]
	require.False(t, flagged, "a yielded run must not set the done flag")

	var resumed []walkresume.State
	second := walkresume.Run{Resume: states[0], Checkpoint: func(st walkresume.State) { resumed = append(resumed, st) }}
	skipped, err := BackfillExternalIDsOnce(context.Background(), m, nil, walkresume.WithRun(second))
	require.NoError(t, err)
	require.False(t, skipped)
	require.NotEmpty(t, resumed)
	require.Equal(t, phaseBooks, resumed[len(resumed)-1].Phase)

	counts := mappingCounts(m)
	require.Len(t, counts, books)
	for pid, n := range counts {
		require.Equal(t, 1, n, "%s was mapped %d times: the resumed leg reprocessed earlier books", pid, n)
	}
	require.Equal(t, "books_only", m.settings[ExternalIDBackfillDoneKey])
}
