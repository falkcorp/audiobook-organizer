// file: internal/books/cutover/m4/orphan_log_test.go
// version: 0.1.0
// guid: 6b0e2f4a-91c3-4d7e-8a52-3f17c9e0d4b8
// last-edited: 2026-12-07

package m4_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/books/cutover/m4"
)

// TestCutover_OrphanRowsAreCountedNotLoggedEach: every orphan row is still set
// aside, but only the first m4.OrphanLogLimit are named in the log, and verify
// logs the total. A production-shaped store has millions of orphan log rows,
// and one line each flooded the journal (and CI's captured output) with
// gigabytes.
func TestCutover_OrphanRowsAreCountedNotLoggedEach(t *testing.T) {
	const orphans = m4.OrphanLogLimit + 15
	raw := map[string]string{}
	for i := range orphans {
		raw[fmt.Sprintf("opv2:log:%s:%020d:%010d", runID(100+i), 1, 1)] = `{"message":"m"}`
	}
	r := newRig(t, withRaw(raw))
	s, err := r.run(t)
	if err != nil {
		t.Fatalf("%v\n%s", err, r.logs)
	}
	if got := len(s.Quarantine); got != orphans {
		t.Errorf("%d rows set aside, want every orphan (%d)", got, orphans)
	}
	logs := r.logs.String()
	if n := strings.Count(logs, "m4: a run-owned row of no run record is quarantined"); n != m4.OrphanLogLimit {
		t.Errorf("%d orphan rows named in the log, want the first %d", n, m4.OrphanLogLimit)
	}
	if n := strings.Count(logs, "further run-owned rows of no run record"); n != 1 {
		t.Errorf("the cap is announced %d times, want once", n)
	}
	if !strings.Contains(logs, fmt.Sprintf(`m4: run-owned rows of no run record were quarantined" rows=%d`, orphans)) {
		t.Errorf("verify did not log the orphan total:\n%s", logs)
	}
}
