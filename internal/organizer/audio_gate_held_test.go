// file: internal/organizer/audio_gate_held_test.go
// guid: be328957-708f-4aa0-aab3-554e854a90c5

package organizer

import (
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/mediainfo"
	"github.com/stretchr/testify/require"
)

func TestAudioGate_HeldBooksAreListedWithTheReason(t *testing.T) {
	advance := freezeRetryClock(t)
	svc, store, _ := setupInPlace(t)
	healthy := false
	calls := fakeProbe(t, func(string) (*mediainfo.MediaInfo, error) {
		if healthy {
			return &mediainfo.MediaInfo{Duration: 3600, Codec: "MP3"}, nil
		}
		return &mediainfo.MediaInfo{}, nil
	})
	b := audioGateBook(t, store, "held", secs(3600), 0, 1)
	gone := audioGateBook(t, store, "gone", secs(3600), 0, 1)
	held := func() map[string]database.HeldImport {
		all, err := store.ListHeldImports(t.Context())
		require.NoError(t, err)
		return all
	}
	run := func(books ...database.Book) {
		g := &audioGate{svc: svc, probesLeft: 10}
		g.evaluate(books, &noopLogger{})
		g.dropPlaced(&noopLogger{})
	}

	run(*b, *gone)
	require.Len(t, held(), 2)
	rec := held()["book:"+b.ID]
	require.Equal(t, database.HeldAudioCheck, rec.Notes[0].Kind)
	require.Contains(t, rec.Notes[0].Reason, "failed to probe")
	require.EqualValues(t, 2, calls.Load())

	// A restart inside the gap: the failed files are not measured again.
	svc = NewService(store)
	run(*b, *gone)
	require.EqualValues(t, 2, calls.Load(), "the retry gap was lost with the restart")

	advance(2 * audioRetryMinInterval)
	healthy = true
	yes := true
	_, err := store.ModifyBook(gone.ID, func(b *database.Book) error { b.MarkedForDeletion = &yes; return nil })
	require.NoError(t, err)
	run(*b)
	require.Empty(t, held(), "a released and a trashed book are still listed")
}
