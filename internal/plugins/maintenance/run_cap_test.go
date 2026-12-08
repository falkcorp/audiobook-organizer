// file: internal/plugins/maintenance/run_cap_test.go
// version: 1.0.0
// guid: 476f929d-1048-43d8-b5ce-bd92691bfd8d
// last-edited: 2026-12-08

package maintenance

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/operations/runcap"
	sdn "github.com/falkcorp/audiobook-organizer/internal/seriesdenumber"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

// The report writers' overwrite forms, for the tests that write a fresh report.
// Production calls the *Mode forms only: every apply may be a resumed attempt.

func writeSeriesDenumberReport(path string, plans []SeriesMergePlan, bookRows []sdn.ReportRow) error {
	return writeSeriesDenumberReportMode(path, plans, bookRows, false)
}

func writeReportRows(path string, rows []sdn.ReportRow) error {
	return writeReportRowsMode(path, rows, false)
}

func writeRewritePathPrefixReport(path string, decisions []rewriteDecision) error {
	return writeRewritePathPrefixReportMode(path, decisions, false)
}

func writeMergeReport(path string, decisions []mergeGroupDecision) error {
	return writeMergeReportMode(path, decisions, false)
}

// splitJoinedNarrators is a fresh run of the v2 shell (no earlier attempt).
func (p *Plugin) splitJoinedNarrators(ctx context.Context, params splitJoinedNarratorsParams, reporter sdk.Reporter) (splitJoinedReport, error) {
	return p.splitJoinedNarratorsResumed(ctx, params, reporter, runcap.Resume{})
}

// capReporter is opIDReporter that keeps the last checkpoint, as the
// registry's op_state_v2 row would.
type capReporter struct {
	opIDReporter
	cmu  sync.Mutex
	last []byte
}

func (r *capReporter) Checkpoint(state any) error {
	b, err := json.Marshal(state)
	if err != nil {
		return err
	}
	r.cmu.Lock()
	r.last = b
	r.cmu.Unlock()
	return nil
}

func (r *capReporter) checkpoint() []byte {
	r.cmu.Lock()
	defer r.cmu.Unlock()
	return r.last
}

// resumedParams is params with the checkpoint merged in, as the registry's
// requeueInPlace does for a ResumeRestart op (top-level keys, overlay wins).
func resumedParams(t *testing.T, params string, checkpoint []byte) json.RawMessage {
	t.Helper()
	m := map[string]any{}
	if err := json.Unmarshal([]byte(params), &m); err != nil {
		t.Fatalf("params: %v", err)
	}
	if len(checkpoint) > 0 {
		if err := json.Unmarshal(checkpoint, &m); err != nil {
			t.Fatalf("checkpoint: %v", err)
		}
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestHeadRunCap_TakesTheResumeKeyOutForTheStrictDecoder(t *testing.T) {
	rep := &capReporter{}
	resume, rest, err := headRunCap(json.RawMessage(`{"limit":3,"run_cap_applied":2}`), rep)
	if err != nil || resume.Applied != 2 || string(rest) != `{"limit":3}` {
		t.Fatalf("got %+v %s %v", resume, rest, err)
	}
	var p struct {
		Limit int `json:"limit"`
	}
	if err := decodeStrictParams(rest, &p); err != nil || p.Limit != 3 {
		t.Fatalf("strict decode of what is left: %v", err)
	}
	if err := resume.Save(runcap.Checkpoint{Applied: 3}); err != nil || string(rep.checkpoint()) != `{"run_cap_applied":3}` {
		t.Fatalf("save went to %s (%v)", rep.checkpoint(), err)
	}
}

func TestWriteReportFileResumable_AppendsOnAResume(t *testing.T) {
	dir := filepath.Join(t.TempDir(), ".reports")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "r.tsv")
	if err := writeReportFileResumable(path, []byte("first\n"), false); err != nil {
		t.Fatal(err)
	}
	if err := writeReportFileResumable(path, []byte("second\n"), true); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(path)
	if string(got) != "first\nsecond\n" {
		t.Fatalf("report = %q", got)
	}
	if err := writeReportFileResumable(path, []byte("fresh\n"), false); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(path); string(got) != "fresh\n" {
		t.Fatalf("a first attempt overwrites: %q", got)
	}
}

// ckptHeadRun reads a HEAD resume's params the way a shell does (headRunCap),
// for a test that calls a core directly.
type ckptHeadRun struct {
	t   *testing.T
	raw json.RawMessage
}

func (c *ckptHeadRun) resume() (runcap.Resume, error) {
	c.t.Helper()
	r, _, err := headRunCap(c.raw, &capReporter{})
	return r, err
}
