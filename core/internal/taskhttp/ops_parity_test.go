// file: core/internal/taskhttp/ops_parity_test.go
// version: 0.1.0
// guid: 5d0b7e31-4c2a-4f8e-9a61-2e7c9f3b8d14
// last-edited: 2026-12-06

package taskhttp

import (
	"fmt"
	"strings"
	"testing"

	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
)

// logEntries are n stored log lines keyed so the fake's string cursor orders
// them as the store's seq cursor does.
func logEntries(n int) []tasks.PageEntry {
	out := make([]tasks.PageEntry, n)
	for i := range n {
		out[i] = tasks.PageEntry{Page: tasks.PageLog, Key: fmt.Sprintf("%08d", i+1), Seq: uint64(i + 1),
			Log: tasks.LogLine{Level: "info", Message: fmt.Sprintf("line %d", i+1), Fields: map[string]string{"cell": "B"}}}
	}
	return out
}

// TestGetLog_Tail: ?tail=N is the last N lines in order, read through a log
// longer than one store page; it redacts like the head read and refuses a bad
// tail, tail with limit, and a run the caller may not view.
func TestGetLog_Tail(t *testing.T) {
	g := newRig(t)
	g.client.add(view("run-1", kindSweep, tasks.StateFailed, "bruce"))
	g.runs.items = logEntries(2500)
	viewer := session("alfred", scopeView, scopeUsers)

	rec := g.do(req{method: "GET", path: "/runs/run-1/log?tail=3", as: viewer})
	if rec.Code != 200 {
		t.Fatalf("= %d\n%s", rec.Code, rec.Body.String())
	}
	var body struct {
		Lines []tasks.LogAppended
		Total int
	}
	decode(t, rec, &body)
	if body.Total != 2500 || len(body.Lines) != 3 || body.Lines[0].Message != "line 2498" || body.Lines[2].Message != "line 2500" {
		t.Fatalf("tail = %+v total %d", body.Lines, body.Total)
	}

	rec = g.do(req{method: "GET", path: "/runs/run-1/log?tail=3", as: session("alfred", scopeView)})
	decode(t, rec, &body)
	if body.Lines[2].Message != "" || body.Lines[2].Fields["cell"] != "" {
		t.Fatalf("a caller without core:users.view reads %+v", body.Lines[2])
	}

	for _, q := range []string{"tail=0", "tail=1001", "tail=x", "tail=5&limit=5"} {
		wantProblem(t, g.do(req{method: "GET", path: "/runs/run-1/log?" + q, as: viewer}), 422, "validation_failed")
	}
	wantProblem(t, g.do(req{method: "GET", path: "/runs/run-zz/log?tail=5", as: viewer}), 404, "tasks.run_not_found")
}

// TestDownloadLog: GET /runs/{id}/log/download is the whole log as a text
// attachment, one line per log line, redacted for the caller. Compression is
// the perimeter's, so the bare mount serves plain text.
func TestDownloadLog(t *testing.T) {
	g := newRig(t)
	g.client.add(view("run-1", kindSweep, tasks.StateSucceeded, "bruce"))
	g.runs.items = logEntries(1500)

	text := func(as []rbac.Permission) []string {
		t.Helper()
		rec := g.do(req{method: "GET", path: "/runs/run-1/log/download", as: session("alfred", as...)})
		if rec.Code != 200 || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/plain") ||
			!strings.Contains(rec.Header().Get("Content-Disposition"), `attachment; filename="run-run-1.log"`) {
			t.Fatalf("= %d %v", rec.Code, rec.Header())
		}
		return strings.Split(strings.TrimSuffix(rec.Body.String(), "\n"), "\n")
	}
	lines := text([]rbac.Permission{scopeView, scopeUsers})
	if len(lines) != 1500 || !strings.HasSuffix(lines[0], ` INFO line 1 cell="B"`) || !strings.HasSuffix(lines[1499], ` INFO line 1500 cell="B"`) {
		t.Fatalf("download = %d lines, first %q last %q", len(lines), lines[0], lines[len(lines)-1])
	}
	if lines = text([]rbac.Permission{scopeView}); strings.Contains(lines[0], "line 1") || !strings.HasSuffix(lines[0], ` INFO  cell=""`) {
		t.Fatalf("a caller without core:users.view reads %q", lines[0])
	}
	wantProblem(t, g.do(req{method: "GET", path: "/runs/run-zz/log/download", as: session("alfred", scopeView)}), 404, "tasks.run_not_found")
}

// TestRunNotify: notify is the definition's Notify resolved by trigger: a kind
// that sets NotifyActivity is quiet even when started by hand, and a kind that
// sets nothing is an alert when started by hand and quiet when the system
// started it.
func TestRunNotify(t *testing.T) {
	quiet := tasks.Kind("batcave.patrol")
	g := newRig(t, func(d *Deps) {
		d.Definitions = append(d.Definitions, tasks.Task(quiet, tasks.TaskSpec[struct{}, struct{}]{
			Title: "Patrol", Effects: tasks.ReadOnly(tasks.Res("batcave", "signal")),
			Perms:  tasks.Permissions{Start: rbac.Need(scopeRun), Manage: rbac.Need(scopeBatcaveManage)},
			Resume: tasks.ResumeContinue, Notify: tasks.NotifyActivity,
			Run:    func(*tasks.RC, struct{}) (struct{}, error) { return struct{}{}, nil }}))
	})
	byHand := view("run-1", kindSweep, tasks.StateSucceeded, "bruce")
	scheduled := view("run-2", kindSweep, tasks.StateSucceeded, "bruce")
	scheduled.Trigger = tasks.TriggerSchedule
	quietByHand := view("run-3", quiet, tasks.StateSucceeded, "bruce")
	for _, v := range []tasks.RunView{byHand, scheduled, quietByHand} {
		g.client.add(v)
	}
	want := map[string]string{"run-1": "alert", "run-2": "activity", "run-3": "activity"}
	rec := g.do(req{method: "GET", path: "/runs", as: session("alfred", scopeView)})
	var body struct{ Runs []runDTO }
	decode(t, rec, &body)
	if len(body.Runs) != 3 {
		t.Fatalf("runs = %+v", body.Runs)
	}
	for _, r := range body.Runs {
		if r.Notify != want[r.ID] {
			t.Errorf("run %s notify = %q, want %q", r.ID, r.Notify, want[r.ID])
		}
	}
}

// TestRunError: a failed run's stored error text is served as error, capped,
// beside the reason token, only to a caller holding core:users.view, and only
// for the states that end with one.
func TestRunError(t *testing.T) {
	g := newRig(t)
	failed := view("run-1", kindSweep, tasks.StateFailed, "bruce")
	failed.Reason = "failed"
	ok := view("run-2", kindSweep, tasks.StateSucceeded, "bruce")
	g.client.add(failed)
	g.client.add(ok)
	long := strings.Repeat("é", maxErrorText)
	g.runs.records = map[tasks.RunID]tasks.RunRecord{
		"run-1": {RunView: failed, Error: long},
		"run-2": {RunView: ok, Error: "left over"},
	}
	get := func(id string, as ...rbac.Permission) runDTO {
		t.Helper()
		var v runDTO
		decode(t, g.do(req{method: "GET", path: "/runs/" + id, as: session("alfred", as...)}), &v)
		return v
	}
	v := get("run-1", scopeView, scopeUsers)
	if v.Reason != "failed" || len(v.Error) > maxErrorText+len("…") || !strings.HasPrefix(v.Error, "éé") || !strings.HasSuffix(v.Error, "…") {
		t.Fatalf("error = %d bytes %q…, reason %q", len(v.Error), v.Error[:8], v.Reason)
	}
	if v := get("run-1", scopeView); v.Error != "" {
		t.Fatalf("a caller without core:users.view reads error %q", v.Error)
	}
	if v := get("run-2", scopeView, scopeUsers); v.Error != "" {
		t.Fatalf("a succeeded run serves error %q", v.Error)
	}
}
