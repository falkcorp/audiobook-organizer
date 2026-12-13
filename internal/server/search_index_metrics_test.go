// file: internal/server/search_index_metrics_test.go
// guid: 2024660e-31f9-4957-85ca-5e9d31589271
//
// Tests for updateSearchIndexMetrics (TODO L3433): books' core index's own
// document count, exported as search_index_docs_total so it can be graphed
// against books_total and catch a divergence like the 2026-08-14 incident
// (67,824 indexed docs vs 63,871 live books) instead of it going unnoticed.

package server

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/falkcorp/audiobook-organizer/internal/metrics/metricstest"
)

// gatherSearchIndexDocsGauge reads search_index_docs_total from the given
// registry (the kind /metrics serves) — mirroring
// gatherResumeFallbackCount in maintenance_resume_fallback_metric_test.go.
// The gauge has no labels, so the first metric in the family is the value.
func gatherSearchIndexDocsGauge(t *testing.T, g prometheus.Gatherer) (float64, bool) {
	t.Helper()
	families, err := g.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	for _, mf := range families {
		if mf.GetName() != "audiobook_organizer_search_index_docs_total" {
			continue
		}
		ms := mf.GetMetric()
		if len(ms) == 0 {
			return 0, false
		}
		return ms[0].GetGauge().GetValue(), true
	}
	return 0, false
}

// TestUpdateSearchIndexMetrics_NilIndexIsNoop: a server handed no book index
// (a test server, or a boot whose books module opened none) must not panic the
// metrics-gathering loop. Treated as "nothing to report".
func TestUpdateSearchIndexMetrics_NilIndexIsNoop(t *testing.T) {
	srv := &Server{}
	srv.updateSearchIndexMetrics() // must not panic
}

// TestUpdateSearchIndexMetrics_TracksDocCount is the acceptance-criteria
// test: the scraped value must track the core index's document count,
// compared against the registry's gathered value (what a real /metrics scrape
// serves). Books reach the index the production way: a store write stages the
// dirty mark, the reconciler drains it.
func TestUpdateSearchIndexMetrics_TracksDocCount(t *testing.T) {
	reg := metricstest.Registry(t)
	srv, live := newLiveServer(t)

	for _, id := range []string{"m1", "m2", "m3"} {
		must(t, createBook(live.Store, id, "Metrics "+id))
	}
	live.Drain(t)

	count := func() uint64 {
		t.Helper()
		n, err := srv.searchIndex.Count(t.Context())
		must(t, err)
		return n
	}
	want := count()
	if want != 3 {
		t.Fatalf("precondition: index holds %d docs after three creates, want 3", want)
	}

	srv.updateSearchIndexMetrics()
	got, ok := gatherSearchIndexDocsGauge(t, reg)
	if !ok {
		t.Fatal("audiobook_organizer_search_index_docs_total absent from the registry after updateSearchIndexMetrics")
	}
	if got != float64(want) {
		t.Errorf("search_index_docs_total = %v, want %d", got, want)
	}

	// A fourth book: the gauge must move with the index, not just match once
	// by coincidence.
	must(t, createBook(live.Store, "m4", "Metrics m4"))
	live.Drain(t)
	if want2 := count(); want2 != want+1 {
		t.Fatalf("precondition: count after one more create = %d, want %d", want2, want+1)
	}
	srv.updateSearchIndexMetrics()
	got2, ok := gatherSearchIndexDocsGauge(t, reg)
	if !ok {
		t.Fatal("audiobook_organizer_search_index_docs_total absent on second read")
	}
	if got2 != float64(want+1) {
		t.Errorf("search_index_docs_total after a create = %v, want %d", got2, want+1)
	}
}
