// file: internal/logger/run_context_test.go
// guid: a2b98274-bfd2-4add-8872-e652c451ad6d

package logger

import (
	"context"
	"log/slog"
	"testing"

	"github.com/falkcorp/mediacore/tasks/taskstest"
)

// A line logged from inside a run is tagged with its id; one from outside is the
// default logger's.
func TestFromContext_TagsARunsLines(t *testing.T) {
	if FromContext(taskstest.NewFakeRun(context.Background(), "demo.kind").RC().Context()) == slog.Default() {
		t.Error("a run's ctx got the untagged default logger")
	}
	if FromContext(context.Background()) != slog.Default() {
		t.Error("a ctx outside a run did not get the default logger")
	}
}
