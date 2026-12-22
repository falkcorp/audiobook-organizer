// file: internal/books/store/embedding_store_band_test.go
// guid: 5fdd0809-f682-4ad7-8aa7-b109cac92f98

package store

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/dedup/unified"
)

func seedBands(t testing.TB, s *EmbeddingStore, n int) {
	t.Helper()
	score := &unified.UnifiedDedupScore{}
	for i := range 14 {
		score.Signals = append(score.Signals, unified.Signal{Kind: unified.SignalKind(fmt.Sprintf("signal_%d", i))})
	}
	for i := range n {
		id, _, err := s.UpsertCandidateNew(DedupCandidate{EntityType: "book", EntityAID: fmt.Sprintf("a%06d", i), EntityBID: fmt.Sprintf("b%06d", i),
			Layer: "exact", Similarity: new(float64(i) / float64(n)), Status: "pending"})
		require.NoError(t, err)
		band := unified.BandMedium
		if i%100 == 0 {
			band = unified.BandCertain
		}
		require.NoError(t, s.UpdateCandidateScore(id, score, band, "v1"))
	}
	require.NoError(t, s.SetCandidateStatusIndexBuilt())
}

// The band shortcut and the worker chunks give the rows, order and total the
// plain filter gives, over more rows than one chunk holds.
func TestListCandidates_BandOverManyChunks(t *testing.T) {
	s := newTestEmbeddingStore(t)
	seedBands(t, s, 1300)
	all, total, err := s.ListCandidates(CandidateFilter{Status: "pending", Limit: 2000})
	require.NoError(t, err)
	require.Equal(t, 1300, total)
	var want []int64
	for _, c := range all {
		if c.Band == unified.BandCertain {
			want = append(want, c.ID)
		}
	}
	require.Len(t, want, 13)
	certain, total, err := s.ListCandidates(CandidateFilter{Status: "pending", Band: unified.BandCertain})
	require.NoError(t, err)
	require.Equal(t, 13, total)
	var got []int64
	for _, c := range certain {
		got = append(got, c.ID)
	}
	require.Equal(t, want, got)
}

func BenchmarkListCandidates_CertainOf20K(b *testing.B) {
	s := newTestEmbeddingStore(b)
	seedBands(b, s, 20_000)
	for b.Loop() {
		_, total, err := s.ListCandidates(CandidateFilter{EntityType: "book", Status: "pending", Band: unified.BandCertain, Limit: 1})
		require.NoError(b, err)
		require.Equal(b, 200, total)
	}
}
