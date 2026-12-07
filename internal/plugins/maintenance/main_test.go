// file: internal/plugins/maintenance/main_test.go
// version: 1.1.0
// guid: 75e031e2-0604-4780-b879-02e3ab356b59
// last-edited: 2026-12-07

package maintenance

import (
	"os"
	"testing"

	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"

	"github.com/falkcorp/audiobook-organizer/internal/telemetry"
)

// gaugeReader reads the process-wide meter provider this package's tests run
// under. TestMain binds it first, before any test, because the OTel global
// delegates to the FIRST provider set and to no later one. Nothing else in
// this package's tests sets the global.
var gaugeReader = sdkmetric.NewManualReader()

// gaugeTestVersion is the link-time version main would hand to
// telemetry.SetVersion; TestMain sets it before the provider so the test can
// tell a meter built after it from one built at package init.
const gaugeTestVersion = "v0.0.0-gauge-test"

func TestMain(m *testing.M) {
	telemetry.SetVersion(gaugeTestVersion)
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(gaugeReader)))
	// Most fixtures name files that do not exist and expect their stored or
	// fingerprint durations to count. Tests of the missing-row rule set it.
	durationFileMissing = func(string) bool { return false }
	os.Exit(m.Run())
}
