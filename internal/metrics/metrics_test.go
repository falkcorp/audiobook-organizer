// file: internal/metrics/metrics_test.go
// guid: 5e6f7a8b-9c0d-1e2f-3a4b-5c6d7e8f9a0b

package metrics

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// TestRegister: Register puts every family on the registry it is given (the
// App's in production), never the default one; a second call on the same
// registry is an error naming the clash, not a panic, so the composition
// root fails boot on it; a fresh registry takes the same collectors again.
func TestRegister(t *testing.T) {
	reg := prometheus.NewRegistry()
	if err := Register(reg); err != nil {
		t.Fatalf("Register on a fresh registry: %v", err)
	}
	if err := Register(reg); err == nil {
		t.Fatal("a second Register on the same registry succeeded; want the already-registered error")
	}
	if err := Register(prometheus.NewRegistry()); err != nil {
		t.Fatalf("Register on a second fresh registry: %v", err)
	}
	if err := Register(nil); err == nil {
		t.Fatal("Register(nil) succeeded")
	}
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	if len(mfs) == 0 {
		t.Fatal("the registry Register filled gathers nothing")
	}
}

func TestSetBooks(t *testing.T) {

	testValues := []int{0, 1, 100, 1000, 10000}

	for _, val := range testValues {
		SetBooks(val)
		t.Logf("Set books gauge to: %d", val)
	}
}

// TestSetSearchIndexDocs pins the search_index_docs_total gauge (TODO
// L3433) against the underlying prometheus.Gauge value, not just "did not
// panic" — SetBooks's own sibling tests only log, which would let a
// mis-wired Set (e.g. onto the wrong var) pass silently.
func TestSetSearchIndexDocs(t *testing.T) {

	testValues := []uint64{0, 1, 100, 67824}

	for _, val := range testValues {
		SetSearchIndexDocs(val)
		if got := testutil.ToFloat64(searchIndexDocsGauge); got != float64(val) {
			t.Errorf("SetSearchIndexDocs(%d): gauge reads %v, want %v", val, got, val)
		}
	}
}

// TestSearchIndexDocsGauge_AppearsInScrape asserts the metric name a
// Prometheus scrape actually sees, via a promhttp handler over the registry
// Register filled (the App's registry, which /metrics serves in
// internal/server), not just the in-process gauge value. Registration living
// in the var block is not enough on its own: Register must actually list
// this gauge for the name to reach a scrape.
func TestSearchIndexDocsGauge_AppearsInScrape(t *testing.T) {
	reg := prometheus.NewRegistry()
	if err := Register(reg); err != nil {
		t.Fatal(err)
	}
	SetSearchIndexDocs(12345)

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	rec := httptest.NewRecorder()
	promhttp.HandlerFor(reg, promhttp.HandlerOpts{}).ServeHTTP(rec, req)

	body := rec.Body.String()
	if !strings.Contains(body, "audiobook_organizer_search_index_docs_total") {
		t.Fatalf("audiobook_organizer_search_index_docs_total not present in a /metrics scrape:\n%.500s", body)
	}
}

func TestSetFolders(t *testing.T) {

	testValues := []int{0, 1, 5, 10, 50}

	for _, val := range testValues {
		SetFolders(val)
		t.Logf("Set folders gauge to: %d", val)
	}
}

func TestSetMemoryAlloc(t *testing.T) {

	testValues := []uint64{
		0,
		1024,              // 1KB
		1024 * 1024,       // 1MB
		1024 * 1024 * 100, // 100MB
	}

	for _, val := range testValues {
		SetMemoryAlloc(val)
		t.Logf("Set memory alloc gauge to: %d bytes", val)
	}
}

func TestSetGoroutines(t *testing.T) {

	testValues := []int{1, 10, 100, 1000}

	for _, val := range testValues {
		SetGoroutines(val)
		t.Logf("Set goroutines gauge to: %d", val)
	}
}

// TestIncSearchCachePatchCapRebuild checks the helper moves the counter the
// /metrics scrape reads.
func TestIncSearchCachePatchCapRebuild(t *testing.T) {
	before := testutil.ToFloat64(searchCachePatchCapRebuildsTotal)
	IncSearchCachePatchCapRebuild()
	if got := testutil.ToFloat64(searchCachePatchCapRebuildsTotal) - before; got != 1 {
		t.Fatalf("search_cache_patch_cap_rebuilds_total rose by %v; want 1", got)
	}
}

// TestIncSearchCacheRebuild checks the helper moves the counter the /metrics
// scrape reads.
func TestIncSearchCacheRebuild(t *testing.T) {
	before := testutil.ToFloat64(searchCacheRebuildsTotal)
	IncSearchCacheRebuild()
	if got := testutil.ToFloat64(searchCacheRebuildsTotal) - before; got != 1 {
		t.Fatalf("search_cache_rebuilds_total rose by %v; want 1", got)
	}
}

func TestSetOpChangeByBookIndexTrusted(t *testing.T) {
	for _, tc := range []struct {
		trusted bool
		want    float64
	}{{true, 1}, {false, 0}} {
		SetOpChangeByBookIndexTrusted(tc.trusted)
		if got := testutil.ToFloat64(opChangeByBookIndexTrustedGauge); got != tc.want {
			t.Errorf("SetOpChangeByBookIndexTrusted(%t): gauge reads %v, want %v", tc.trusted, got, tc.want)
		}
	}
}

func TestSetOpsV2TimelineIndexTrusted(t *testing.T) {
	for _, tc := range []struct {
		trusted bool
		want    float64
	}{{true, 1}, {false, 0}} {
		SetOpsV2TimelineIndexTrusted(tc.trusted)
		if got := testutil.ToFloat64(opsV2TimelineIndexTrustedGauge); got != tc.want {
			t.Errorf("SetOpsV2TimelineIndexTrusted(%t): gauge reads %v, want %v", tc.trusted, got, tc.want)
		}
	}
}
