// file: internal/plugins/maintenance/retired_versions_gauge_test.go
// version: 1.1.2
// guid: 8b14c6e2-7d39-4a51-b0e8-2f65a9d13c47
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/falkcorp/audiobook-organizer/internal/abandonedcalls"
	"github.com/falkcorp/audiobook-organizer/internal/telemetry"
)

// TestRetiredStatsAbandonedIsExportedAsAGauge: the process-wide abandoned counter that gates the
// retired-versions file stat is the one exported as
// audiobook_organizer_ops_abandoned_calls{source="retired_versions_stat"}, so an
// alert sees the same number the cap does.
func TestRetiredStatsAbandonedIsExportedAsAGauge(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })
	registerAbandonedGauge(abandonedcalls.New(mp))

	point := func() (int64, bool) {
		var rm metricdata.ResourceMetrics
		require.NoError(t, reader.Collect(context.Background(), &rm))
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				if m.Name != "audiobook_organizer.ops.abandoned_calls" || sm.Scope.Name != telemetry.ScopePrefix+abandonedcalls.Scope {
					continue
				}
				for _, dp := range m.Data.(metricdata.Gauge[int64]).DataPoints {
					if src, _ := dp.Attributes.Value(telemetry.Source); src.AsString() == "retired_versions_stat" {
						return dp.Value, true
					}
				}
			}
		}
		return 0, false
	}
	base, ok := point()
	require.True(t, ok, "the series exists before anything is abandoned")
	retiredStatsAbandoned.Add(5)
	t.Cleanup(func() { retiredStatsAbandoned.Add(-5) })
	got, _ := point()
	require.Equal(t, base+5, got, "the gauge follows the counter the cap reads")
}

// TestAbandonedGaugeIsRegisteredLazily: with the process-wide provider that TestMain bound, the gauge is
// on the meter once the package's start-up hook has run (newRetiredVersionsFixer(&Plugin{})), reading the
// counter the cap reads, and under the books scope (abandonedcalls.Scope) with the version
// telemetry.SetVersion supplied. Package init must not have registered it: that
// would have built the books meter before SetVersion and stamped it
// "unknown", which this test fails on.
func TestAbandonedGaugeIsRegisteredLazily(t *testing.T) {
	newRetiredVersionsFixer(&Plugin{})

	var rm metricdata.ResourceMetrics
	point := func() (int64, string, bool) {
		require.NoError(t, gaugeReader.Collect(context.Background(), &rm))
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				if m.Name != "audiobook_organizer.ops.abandoned_calls" || sm.Scope.Name != telemetry.ScopePrefix+abandonedcalls.Scope {
					continue
				}
				for _, dp := range m.Data.(metricdata.Gauge[int64]).DataPoints {
					if s, _ := dp.Attributes.Value(telemetry.Source); s.AsString() == "retired_versions_stat" {
						return dp.Value, sm.Scope.Version, true
					}
				}
			}
		}
		return 0, "", false
	}
	base, version, ok := point()
	require.True(t, ok, "the retired_versions_stat series is on the global meter before anything is abandoned")
	require.Equal(t, telemetry.Version(), version, "the books meter was built after telemetry.SetVersion")
	require.NotEqual(t, "unknown", version)

	retiredStatsAbandoned.Add(3)
	t.Cleanup(func() { retiredStatsAbandoned.Add(-3) })
	got, _, _ := point()
	require.Equal(t, base+3, got, "the series follows the counter the cap reads")
}
