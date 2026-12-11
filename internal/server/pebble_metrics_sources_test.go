// file: internal/server/pebble_metrics_sources_test.go
// version: 1.1.2
// guid: 4af3bbc9-4f8d-4fe4-9da3-1c7942a13084
// last-edited: 2026-11-07

package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/stretchr/testify/require"
)

// TestMetricsScrape_ExportsPebbleSeriesForMainStore scrapes the registry a
// real NewServer attached (the production wiring path, not a hand-registered collector)
// and asserts the pebble_* series appear for the main store. It fails if
// Server.AttachMetrics stops registering the collector (metrics.Register(reg) on
// the App's Provider registry) or if NewServer stops calling
// registerPebbleMetricsSources.
func TestMetricsScrape_ExportsPebbleSeriesForMainStore(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	body := scrapeBody(t, server)

	for _, want := range []string{
		`audiobook_organizer_pebble_block_cache_hits_total{store="main"}`,
		`audiobook_organizer_pebble_read_amplification{store="main"}`,
		`audiobook_organizer_pebble_l0_sublevels{store="main"}`,
		`audiobook_organizer_pebble_compaction_debt_bytes{store="main"}`,
		`audiobook_organizer_pebble_level_bytes_compacted_total{level="6",store="main"}`,
	} {
		require.Contains(t, body, want)
	}
	for line := range strings.SplitSeq(body, "\n") {
		if strings.HasPrefix(line, "audiobook_organizer_pebble_") && strings.Contains(line, "{store=\"main\"}") {
			t.Log(line)
		}
	}
}

// scrapeBody serves one scrape of the registry srv attached, as the kernel's
// /metrics mount serves the App's Provider registry (F8-04a).
func scrapeBody(t *testing.T, srv *Server) string {
	t.Helper()
	w := httptest.NewRecorder()
	promhttp.HandlerFor(srv.metricsGatherer(), promhttp.HandlerOpts{}).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	require.Equal(t, http.StatusOK, w.Code)
	return w.Body.String()
}

// Shutdown must drop this server's closures from the global collector (so they
// stop pinning the Server), but a late shutdown of an OLD server must not
// remove the sources a newer server installed over it.
func TestUnregisterPebbleMetricsSources_OnlyRemovesOwn(t *testing.T) {
	oldSrv, cleanupOld := setupTestServer(t)
	defer cleanupOld()
	newSrv, cleanupNew := setupTestServer(t) // replaces oldSrv's sources
	defer cleanupNew()

	const series = `audiobook_organizer_pebble_read_amplification{store="main"}`

	oldSrv.unregisterPebbleMetricsSources()
	require.Contains(t, scrapeBody(t, newSrv), series, "old server's shutdown removed the newer server's source")

	newSrv.unregisterPebbleMetricsSources()
	require.NotContains(t, scrapeBody(t, newSrv), series, "unregister left the source installed")

	newSrv.unregisterPebbleMetricsSources() // idempotent
}
