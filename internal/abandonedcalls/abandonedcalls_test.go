// file: internal/abandonedcalls/abandonedcalls_test.go
// version: 1.0.0
// guid: c7891ab5-4c69-4e80-a758-cd71c62a4b66
// last-edited: 2026-12-07

package abandonedcalls

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/falkcorp/audiobook-organizer/internal/telemetry"
)

// newRig builds a gauge on a private provider and a collector of its metrics
// by name. The scope must be books' (05-metrics §13): collect fails the test
// on a metric under any other scope.
func newRig(t *testing.T) (*Gauge, func() map[string]metricdata.Metrics) {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })
	collect := func() map[string]metricdata.Metrics {
		var rm metricdata.ResourceMetrics
		if err := reader.Collect(context.Background(), &rm); err != nil {
			t.Fatalf("Collect: %v", err)
		}
		out := map[string]metricdata.Metrics{}
		for _, sm := range rm.ScopeMetrics {
			if sm.Scope.Name != telemetry.ScopePrefix+Scope {
				t.Fatalf("metric under scope %q, want %q", sm.Scope.Name, telemetry.ScopePrefix+Scope)
			}
			for _, m := range sm.Metrics {
				out[m.Name] = m
			}
		}
		return out
	}
	return New(mp), collect
}

// abandonedPoints returns source -> value for ops.abandoned_calls.
func abandonedPoints(t *testing.T, m map[string]metricdata.Metrics) map[string]int64 {
	t.Helper()
	out := map[string]int64{}
	g, ok := m["audiobook_organizer.ops.abandoned_calls"].Data.(metricdata.Gauge[int64])
	if !ok {
		return out
	}
	for _, dp := range g.DataPoints {
		src, _ := dp.Attributes.Value(telemetry.Source)
		out[src.AsString()] += dp.Value
	}
	return out
}

// TestAbandonedCalls_ReportsEachSource: a registered counter is on the gauge
// from registration (0), follows the counter, is labeled by its source name,
// sums counters that share a name, and disappears once unregistered
// (idempotently). Run with -race: the counters change while collecting.
func TestAbandonedCalls_ReportsEachSource(t *testing.T) {
	rec, collect := newRig(t)
	if got := abandonedPoints(t, collect()); len(got) != 0 {
		t.Fatalf("no source registered, got points %v", got)
	}
	var resolver, stat, stat2 atomic.Int64
	unregResolver := rec.Register(SourceRepairsResolver, &resolver)
	unregStat := rec.Register(SourceRetiredVersionsStat, &stat)
	rec.Register(SourceRetiredVersionsStat, &stat2)
	if got := abandonedPoints(t, collect()); got[SourceRepairsResolver] != 0 || got[SourceRetiredVersionsStat] != 0 || len(got) != 2 {
		t.Fatalf("registered sources must read 0 from registration, got %v", got)
	}
	resolver.Store(3)
	stat.Store(2)
	stat2.Store(4)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 50 {
				resolver.Add(1)
				resolver.Add(-1)
			}
		})
	}
	for range 10 {
		collect()
	}
	wg.Wait()
	got := abandonedPoints(t, collect())
	if got[SourceRepairsResolver] != 3 || got[SourceRetiredVersionsStat] != 6 {
		t.Errorf("points = %v, want repairs_resolver 3 and retired_versions_stat 2+4=6", got)
	}
	unregResolver()
	unregResolver() // idempotent
	got = abandonedPoints(t, collect())
	if _, still := got[SourceRepairsResolver]; still || got[SourceRetiredVersionsStat] != 6 {
		t.Errorf("after unregistering the resolver, points = %v", got)
	}
	unregStat()
	if got := abandonedPoints(t, collect()); got[SourceRetiredVersionsStat] != 4 {
		t.Errorf("after unregistering one stat counter, points = %v, want 4 left", got)
	}
}
