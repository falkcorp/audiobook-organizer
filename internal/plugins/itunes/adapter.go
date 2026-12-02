// file: internal/plugins/itunes/adapter.go
// version: 1.1.1
// guid: c0d1e2f3-a4b5-6c7d-8e9f-0a1b2c3d4e5f
// last-edited: 2026-12-02

package itunes

import (
	"fmt"
	"log/slog"

	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

// loggerWrapper wraps an SDK reporter and implements logger.Logger.
// It delegates logging to the SDK reporter's slog.Logger and forwards progress updates
// to the reporter so that service methods can use the standard logger.Logger interface.
type loggerWrapper struct {
	reporter sdk.Reporter
	slog     *slog.Logger
}

// NewLoggerWrapper creates a logger that wraps an SDK reporter.
func NewLoggerWrapper(reporter sdk.Reporter) logger.Logger {
	return &loggerWrapper{
		reporter: reporter,
		slog:     reporter.Logger(),
	}
}

// format renders a printf-style message and neutralises control characters in
// the result. The args are file paths, tags and error strings that a request can
// choose; this wrapper hands a bare slog.Logger the SDK reporter owns, which
// writes the message verbatim, so unlike logger.StandardLogger nothing
// downstream would. This is the barrier for go/log-injection on this sink.
func (lw *loggerWrapper) format(msg string, args []any) string {
	return logger.SanitizeLogValue(fmt.Sprintf(msg, args...))
}

func (lw *loggerWrapper) Trace(msg string, args ...any) {
	// Trace is converted to Debug for slog
	lw.slog.Debug(lw.format(msg, args))
}

func (lw *loggerWrapper) Debug(msg string, args ...any) {
	lw.slog.Debug(lw.format(msg, args))
}

func (lw *loggerWrapper) Info(msg string, args ...any) {
	lw.slog.Info(lw.format(msg, args))
}

func (lw *loggerWrapper) Warn(msg string, args ...any) {
	lw.slog.Warn(lw.format(msg, args))
}

func (lw *loggerWrapper) Error(msg string, args ...any) {
	lw.slog.Error(lw.format(msg, args))
}

func (lw *loggerWrapper) UpdateProgress(current, total int, message string) {
	// Delegate to the reporter
	_ = lw.reporter.UpdateProgress(current, total, message)
}

func (lw *loggerWrapper) RecordChange(change logger.Change) {
	// No-op for SDK reporters (they don't track changes)
}

func (lw *loggerWrapper) ChangeCounters() map[string]int {
	// No-op for SDK reporters
	return make(map[string]int)
}

func (lw *loggerWrapper) IsCanceled() bool {
	// Delegate to the reporter
	return lw.reporter.IsCanceled()
}

func (lw *loggerWrapper) With(subsystem string) logger.Logger {
	// For now, just return self — the subsystem context could be added to future logs
	// This is a simplified implementation since we delegate to slog
	return lw
}
