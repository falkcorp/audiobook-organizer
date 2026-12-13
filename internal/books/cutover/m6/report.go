// file: internal/books/cutover/m6/report.go
// guid: 0699342a-cff3-4c41-87a1-25c400aeba93

package m6

import (
	"fmt"
	"sort"
	"strings"
	"sync"
)

// Entry is one line of the step's report (05-metadata M1.10: "per kind, the
// instances it would write, their IDs, the trust it would carry and every row it
// would quarantine"). Detail never holds a secret or a row's value.
type Entry struct {
	// Kind is instance, trust, job, root, mapping, rule, note or quarantine.
	Kind   string
	ID     string
	Detail string
}

// Report collects the entries of a run, in a Plan and a real run alike.
type Report struct {
	mu      sync.Mutex
	entries []Entry
}

// Entries is a copy of the entries so far, in the order recorded.
func (r *Report) Entries() []Entry {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Entry(nil), r.entries...)
}

// Lines renders the report for an operator (the dry run's preview): the
// count per kind, then every entry as "<kind> <id>: <detail>" in the order
// recorded. Detail never holds a secret or a row's value, so neither does a
// line.
func (r *Report) Lines() []string {
	by := r.ByKind()
	kinds := make([]string, 0, len(by))
	for k := range by {
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)
	counts := make([]string, 0, len(kinds))
	for _, k := range kinds {
		counts = append(counts, fmt.Sprintf("%s=%d", k, by[k]))
	}
	out := []string{"M6 plan: " + strings.Join(counts, " ")}
	if len(kinds) == 0 {
		out[0] = "M6 plan: nothing to migrate"
	}
	for _, e := range r.Entries() {
		line := e.Kind + " " + e.ID
		if e.Detail != "" {
			line += ": " + e.Detail
		}
		out = append(out, line)
	}
	return out
}

// ByKind counts the entries per kind.
func (r *Report) ByKind() map[string]int {
	out := map[string]int{}
	for _, e := range r.Entries() {
		out[e.Kind]++
	}
	return out
}

// IDs is the sorted IDs of the entries of kind.
func (r *Report) IDs(kind string) []string {
	var out []string
	for _, e := range r.Entries() {
		if e.Kind == kind {
			out = append(out, e.ID)
		}
	}
	sort.Strings(out)
	return out
}

// report records e when the run has a Report.
func (m *Migration) report(e Entry) {
	if m.cfg.Report == nil {
		return
	}
	m.cfg.Report.mu.Lock()
	defer m.cfg.Report.mu.Unlock()
	m.cfg.Report.entries = append(m.cfg.Report.entries, e)
}
