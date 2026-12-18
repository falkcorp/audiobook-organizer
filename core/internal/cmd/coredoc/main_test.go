// file: core/internal/cmd/coredoc/main_test.go
// guid: 2c9e4b71-8a5d-4e03-b6f2-d17a3e05c948

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// TestCheckCatchesEveryKindOfDrift writes the reference into a temp directory,
// then shows -check passes on it and fails on a changed, a missing and an
// extra file.
func TestCheckCatchesEveryKindOfDrift(t *testing.T) {
	if testing.Short() {
		t.Skip("boots core; the coredoc-gate target runs the real check")
	}
	dir := t.TempDir()
	var out bytes.Buffer
	if err := run(t.Context(), dir, false, &out); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := run(t.Context(), dir, true, &out); err != nil {
		t.Fatalf("check of a fresh reference: %v\n%s", err, out.String())
	}
	for name, mutate := range map[string]func(){
		"changed": func() { appendTo(t, filepath.Join(dir, "routes.md"), "| GET | /x |\n") },
		"missing": func() { must(t, os.Remove(filepath.Join(dir, "tasks.md"))) },
		"extra":   func() { must(t, os.WriteFile(filepath.Join(dir, "old.md"), []byte("x"), 0o644)) },
	} {
		mutate()
		out.Reset()
		if err := run(t.Context(), dir, true, &out); err == nil {
			t.Errorf("%s file: check passed, want stale", name)
		}
		if err := run(t.Context(), dir, false, &out); err != nil {
			t.Fatalf("rewrite after %s: %v", name, err)
		}
		if _, err := os.Stat(filepath.Join(dir, "old.md")); err == nil {
			t.Errorf("%s: write left a file coredoc no longer generates", name)
		}
	}
}

func TestPrintableEscapesSeparators(t *testing.T) {
	if got, want := printable("jobs\x00\x01"), `jobs\x00\x01`; got != want {
		t.Errorf("printable = %q, want %q", got, want)
	}
}

func TestCellKeepsOneTableRow(t *testing.T) {
	if got := cell(" a|b\nc "); got != `a\|b c` {
		t.Errorf("cell = %q", got)
	}
}

func TestSchemaFacts(t *testing.T) {
	typ, def, desc := schemaFacts([]byte(`{"type":["string","null"],"enum":["a","b"],"default": "a","description":"d"}`))
	if typ != `string or null (one of "a", "b")` || def != `"a"` || desc != "d" {
		t.Errorf("schemaFacts = %q, %q, %q", typ, def, desc)
	}
	if typ, def, desc := schemaFacts(nil); typ+def+desc != "" {
		t.Errorf("schemaFacts(nil) = %q, %q, %q", typ, def, desc)
	}
}

func TestStandardCollectors(t *testing.T) {
	for _, n := range []string{"go_goroutines", "process_cpu_seconds_total", "promhttp_metric_handler_requests_total"} {
		if !standardCollector(n) {
			t.Errorf("%s: not standard", n)
		}
	}
	if standardCollector("mediacore_ai_inflight") {
		t.Error("a core family counted as standard")
	}
}

func appendTo(t *testing.T, path, s string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	must(t, err)
	_, err = f.WriteString(s)
	must(t, err)
	must(t, f.Close())
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestConfigDefaultIsPortable(t *testing.T) {
	for _, c := range []struct {
		path, value string
		cpus        int
		want        string
	}{
		{"core.index.reconcile.workers", "2", 2, "runtime.NumCPU()"},
		{"core.tasks.cpu_slots", "10", 10, "runtime.NumCPU()"},
		{"core.backup.hash_workers", "2", 2, "min(4, runtime.NumCPU())"},
		{"core.library.hash.workers_per_device", "4", 10, "min(4, runtime.NumCPU())"},
		{"core.tasks.cpu_slots", "8", 10, "8"},
		{"other", "4", 4, "4"},
	} {
		if got := configDefault(c.path, c.value, c.cpus); got != c.want {
			t.Errorf("%s at %d CPUs: got %s, want %s", c.path, c.cpus, got, c.want)
		}
	}
}
