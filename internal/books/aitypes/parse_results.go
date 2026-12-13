// file: internal/books/aitypes/parse_results.go
// guid: ebb53364-d5c4-472d-be6d-c762ebfa8f88

package aitypes

import (
	"context"
	"sync/atomic"

	"go.opentelemetry.io/otel/metric"

	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/telemetry"
)

// The scan-phase parse tasks; the values are the ai.parse_results task label.
const (
	TaskFilenameParse  = "filename_parse"
	TaskAudiobookParse = "audiobook_parse"
	TaskBatchParse     = "batch_parse"
)

var parseResultsLog = logger.New("ai.metrics")

// parseResults is books' ai.parse_results counter (05-ai §8: books' own
// family, recorded by books' scan-phase parser). Created on first use from the
// global meter provider; a test swaps its own with SetParseResultsMeterForTest.
var parseResults atomic.Pointer[metric.Int64Counter]

func parseResultsCounter() metric.Int64Counter {
	if c := parseResults.Load(); c != nil {
		return *c
	}
	c := newParseResults(telemetry.Meter("ai"))
	if parseResults.CompareAndSwap(nil, &c) {
		return c
	}
	return *parseResults.Load()
}

// newParseResults builds the counter. The metric package returns a no-op
// instrument alongside any error, so a failure degrades to a missing series.
func newParseResults(m metric.Meter) metric.Int64Counter {
	c, err := m.Int64Counter("ai.parse_results",
		metric.WithUnit("{result}"),
		metric.WithDescription("Scan-phase AI parse results per item: accepted (usable) or not."))
	if err != nil {
		parseResultsLog.Warn("ai metrics: ai.parse_results could not be created; the series will be missing: %v", err)
	}
	return c
}

// SetParseResultsMeterForTest records ai.parse_results on m from now on.
func SetParseResultsMeterForTest(m metric.Meter) {
	c := newParseResults(m)
	parseResults.Store(&c)
}

// RecordParseResult counts one item of an AI parse at its final disposition.
// accepted means the model's result was usable (at least one field merged),
// not that it was high-confidence: nothing compares ParsedMetadata.Confidence.
func RecordParseResult(task string, accepted bool) {
	parseResultsCounter().Add(context.Background(), 1,
		metric.WithAttributes(telemetry.Task.String(task), telemetry.Accepted.Bool(accepted)))
}
