// file: core/health/diagnostics/export_test.go
// version: 1.0.0
// guid: 20b184c5-2d48-477e-a3f2-dce9e82377db
// last-edited: 2026-11-11

package diagnostics_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/health/diagnostics"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/tasks/taskstest"
)

// erasedTask is the hidden method the executor reads a definition's body
// through (core/tasks/erased.go); the test runs the body the way the executor
// does.
type erasedTask interface {
	ExecutorRunners() (decode func(json.RawMessage) (any, error),
		task *tasks.TaskSpec[any, json.RawMessage], batch *tasks.BatchSpec[any, any, json.RawMessage], fixer *tasks.FixerSpec[any, any])
}

func runDefinition(t *testing.T, def tasks.Definition, rc *tasks.RC, params string) (json.RawMessage, error) {
	t.Helper()
	e, ok := def.(erasedTask)
	if !ok {
		t.Fatalf("%T does not expose its runners", def)
	}
	decode, task, _, _ := e.ExecutorRunners()
	if task == nil || task.Run == nil {
		t.Fatalf("%s has no task body", def.Kind())
	}
	p, err := decode(json.RawMessage(params))
	if err != nil {
		t.Fatalf("decode params: %v", err)
	}
	return task.Run(rc, p)
}

// nativeExporter is an exporter over a fresh directory whose viewer holds
// core:system.manage, with one contributed section.
func nativeExporter(t *testing.T) (*fixture, *diagnostics.Exporter) {
	t.Helper()
	f := newFixture(t)
	e := f.exporter(viewerOf("core:system.manage"), diagnostics.CoreSources{}, contributor{{
		Name: "batcave.log", Perm: manage,
		Write: func(_ context.Context, w diagnostics.Writer, _ diagnostics.Viewer) error {
			return w.JSON("entries.json", map[string]string{"case": "Hush"})
		},
	}})
	return f, e
}

func TestExportTask_Conformance(t *testing.T) {
	_, e := nativeExporter(t)
	def := diagnostics.ExportTask(e)
	taskstest.Conformance(t, def)

	if got, want := def.Kind(), tasks.Kind("core.diagnostics.export"); got != want {
		t.Fatalf("Kind = %q, want %q", got, want)
	}
	if def.Shape() != tasks.ShapeTask {
		t.Fatalf("Shape = %v, want ShapeTask", def.Shape())
	}
	c := tasks.CommonOf(def)
	if c.Title == "" || c.Help == "" {
		t.Errorf("Title %q and Help %q must both be set", c.Title, c.Help)
	}
	if !c.Effects.Declared() || !c.Effects.IsReadOnly() {
		t.Errorf("Effects must be ReadOnly, got read-only=%v declared=%v", c.Effects.IsReadOnly(), c.Effects.Declared())
	}
	if len(c.Effects.ReadSet()) != 0 || len(c.Effects.WriteSet()) != 0 || len(c.Effects.DeleteSet()) != 0 {
		t.Errorf("Effects name no resource, got reads %v writes %v deletes %v",
			c.Effects.ReadSet(), c.Effects.WriteSet(), c.Effects.DeleteSet())
	}
	if c.Resume != tasks.ResumeDrop {
		t.Errorf("Resume = %v, want ResumeDrop", c.Resume)
	}
	if c.Timeout != 30*time.Minute {
		t.Errorf("Timeout = %v, want 30m", c.Timeout)
	}
	if c.Priority != 0 {
		t.Errorf("Priority = %v, want the default (unset)", c.Priority)
	}
	if c.Schedule != nil {
		t.Errorf("Schedule must be none, got key %q", c.Schedule.ConfigKey())
	}
	if c.Perms.Start.Kind() != rbac.KindAllOf || c.Perms.Start.String() != "core:system.manage" {
		t.Errorf("Perms.Start = %v (kind %v), want Need(core:system.manage)", c.Perms.Start, c.Perms.Start.Kind())
	}
	if !c.Perms.Cancel.IsZero() || !c.Perms.Approve.IsZero() || !c.Perms.View.IsZero() || c.Perms.StartableByViewers != "" {
		t.Errorf("only Perms.Start is declared, got %+v", c.Perms)
	}
	if c.Approval != nil || c.Debounce != nil || c.Yields || len(c.NotWhile) != 0 {
		t.Errorf("no approval, debounce, yield or NotWhile is declared, got %+v", c)
	}
}

// plainRun is a fake run whose ID is a plain name, as the executor's are
// (the fake's own ID has dots, which the bundle refuses as a file name).
type plainRun struct{ *taskstest.FakeRun }

func (plainRun) RunID() tasks.RunID { return "run-hush" }

func plainRC() *tasks.RC {
	return tasks.NewRC(plainRun{taskstest.NewFakeRun(context.Background(), diagnostics.ExportKind)})
}

// TestExportTask_RunIsTheNativeBody: the kind's Run is Exporter.Export: it
// builds the run's bundle for the run's stamped actor and returns its file and
// redaction counts.
func TestExportTask_RunIsTheNativeBody(t *testing.T) {
	f, e := nativeExporter(t)
	rc := plainRC()

	raw, err := runDefinition(t, diagnostics.ExportTask(e), rc, `{"actor_id":"bruce","perms":["core:system.manage"],"sections":["batcave.log"]}`)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	var got diagnostics.ExportResult
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("result %s: %v", raw, err)
	}
	if want := diagnostics.BundleFile(string(rc.RunID())); got.File != want {
		t.Fatalf("File = %q, want %q", got.File, want)
	}
	files := f.zipFiles(got.File)
	if _, ok := files["batcave.log/entries.json"]; !ok {
		t.Fatalf("the bundle lacks the requested section: %v", names(files))
	}
	if m := manifestOf(t, files); m.ActorID != "bruce" || len(m.Sections) != 1 {
		t.Errorf("manifest = %+v, want bruce's run with the one requested section", m)
	}
}

// TestExportTask_RunRefusesWithoutSnapshot: a run whose params carry no
// permission snapshot fails with ErrNoPermsSnapshot and writes no file.
func TestExportTask_RunRefusesWithoutSnapshot(t *testing.T) {
	f, e := nativeExporter(t)
	rc := plainRC()
	raw, err := runDefinition(t, diagnostics.ExportTask(e), rc, `{"actor_id":"bruce"}`)
	if !errors.Is(err, diagnostics.ErrNoPermsSnapshot) {
		t.Fatalf("err = %v, want ErrNoPermsSnapshot", err)
	}
	if raw != nil {
		t.Errorf("a failed run stores no result, got %s", raw)
	}
	if entries, _ := os.ReadDir(f.dir); len(entries) != 0 {
		t.Errorf("a refused run left %d files", len(entries))
	}
}

func TestExportTask_NilExporterFailsRegistration(t *testing.T) {
	def := diagnostics.ExportTask(nil)
	if len(tasks.Problems(def)) == 0 {
		t.Fatal("a nil exporter must be a constructor problem so registration fails closed")
	}
}
