// file: internal/logger/logger.go
// guid: f47ac10b-58cc-4372-a567-0e02b2c3d479

package logger

import (
	"context"
	"log/slog"

	"github.com/falkcorp/mediacore/tasks"
)

// Level represents a log severity level.
type Level int

const (
	LevelTrace Level = iota
	LevelDebug
	LevelInfo
	LevelWarn
	LevelError
)

// String returns the level name for display.
func (l Level) String() string {
	switch l {
	case LevelTrace:
		return "trace"
	case LevelDebug:
		return "debug"
	case LevelInfo:
		return "info"
	case LevelWarn:
		return "warn"
	case LevelError:
		return "error"
	default:
		return "unknown"
	}
}

// LevelLogger is the leveled logging surface. Most consumers want only this.
type LevelLogger interface {
	Trace(msg string, args ...any)
	Debug(msg string, args ...any)
	Info(msg string, args ...any)
	Warn(msg string, args ...any)
	Error(msg string, args ...any)
}

// ProgressReporter reports operation progress. No-op on StandardLogger.
type ProgressReporter interface {
	// Progress reporting (operations only; no-op on StandardLogger)
	UpdateProgress(current, total int, message string)
}

// CancellationReporter exposes whether the surrounding operation was canceled.
type CancellationReporter interface {
	// Operation awareness
	IsCanceled() bool
}

// SubLoggerFactory derives a child logger scoped to a subsystem.
type SubLoggerFactory interface {
	// Create child logger with subsystem prefix
	With(subsystem string) Logger
}

// Logger is the central interface for logging, progress and cancellation.
//
// It is the composition of the interfaces above, so a consumer that needs only
// one of them can ask for that one.
type Logger interface {
	LevelLogger
	ProgressReporter
	CancellationReporter
	SubLoggerFactory
}

// Compile-time assertion that StandardLogger fully implements Logger.
var _ Logger = (*StandardLogger)(nil)

// FromContext returns the default slog.Logger, tagged with op_id when ctx
// descends from a job run (tasks.RunIDFrom), so a line a run emits names it.
func FromContext(ctx context.Context) *slog.Logger {
	if id := tasks.RunIDFrom(ctx); id != "" {
		return slog.Default().With("op_id", string(id))
	}
	return slog.Default()
}
