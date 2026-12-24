// file: internal/metafetch/openlibrary_import_capture_test.go
// guid: 4f641d5c-52b0-4caf-9154-7a1919c24992

package metafetch

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
)

type logLineReporter struct {
	mu    sync.Mutex
	lines []string
}

func (r *logLineReporter) UpdateProgress(int, int, string) error { return nil }
func (r *logLineReporter) IsCanceled() bool                      { return false }
func (r *logLineReporter) Log(level, message string, _ *string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if level == "error" {
		r.lines = append(r.lines, message)
	}
	return nil
}

// Import starts one goroutine per dump type and each closes over its own type.
// With no store open every one fails, naming its type: all of them must be
// named once, and none may be left marked as importing.
func TestOpenLibraryImport_EachDumpTypeRunsOnce(t *testing.T) {
	svc := NewOpenLibraryServiceWithStore(nil)
	rep := &logLineReporter{}
	types := []string{"authors", "editions", "works"}
	if err := svc.Import(context.Background(), rep, t.TempDir(), types); err == nil {
		t.Fatal("import with no store open succeeded")
	}

	var got []string
	for _, line := range rep.lines {
		got = append(got, strings.SplitN(line, " ", 2)[0])
	}
	slices.Sort(got)
	if !slices.Equal(got, types) {
		t.Fatalf("failed imports named %v, want %v (lines %q)", got, types, rep.lines)
	}
	if len(svc.Importing) != 0 {
		t.Fatalf("still marked importing: %v", svc.Importing)
	}
}
