// file: internal/plugins/maintenance/deps_head_test.go
// guid: ed9f792d-f27d-41a3-99b7-3b59fb70b1dc

package maintenance

import (
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"log/slog"

	"github.com/falkcorp/audiobook-organizer/internal/operations"
)

// sdkToOpsAdapter wraps sdk.Reporter so that existing server helpers that
// accept operations.ProgressReporter can be called from UOS Run functions.
//
// Key difference:
//   - v1 ProgressReporter: Log(level string, message string, details *string) error
//   - v2 sdk.Reporter:     Log(level slog.Level, message string, attrs ...slog.Attr) error
type sdkToOpsAdapter struct {
	r taskkit.Reporter
}

// newOpsAdapter creates a v1 ProgressReporter backed by a v2 sdk.Reporter.
func newOpsAdapter(r taskkit.Reporter) operations.ProgressReporter {
	return &sdkToOpsAdapter{r: r}
}

func (a *sdkToOpsAdapter) UpdateProgress(current, total int, message string) error {
	return a.r.UpdateProgress(current, total, message)
}

func (a *sdkToOpsAdapter) Log(level, message string, details *string) error {
	var slogLevel slog.Level
	switch level {
	case "debug":
		slogLevel = slog.LevelDebug
	case "warn", "warning":
		slogLevel = slog.LevelWarn
	case "error":
		slogLevel = slog.LevelError
	default:
		slogLevel = slog.LevelInfo
	}
	var attrs []slog.Attr
	if details != nil {
		attrs = append(attrs, slog.String("details", *details))
	}
	return a.r.Log(slogLevel, message, attrs...)
}

func (a *sdkToOpsAdapter) IsCanceled() bool {
	return a.r.IsCanceled()
}
