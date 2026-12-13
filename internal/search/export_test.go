// file: internal/search/export_test.go
// guid: 3b6f9d12-47a8-4e05-b1c3-8d2a5e7f0914

package search

import "slices"

// PerUserFieldNamesForTest lists the translator's per-user field names, sorted,
// for the external parity test.
func PerUserFieldNamesForTest() []string {
	names := make([]string, 0, len(perUserFieldSet))
	for name := range perUserFieldSet {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// IntervalInstant and IntervalCases are the date interval table
// (date_interval_test.go) for the external index-answer tests.
var IntervalInstant = intervalInstant

// IntervalCase is one row of IntervalCases.
type IntervalCase struct {
	Term string
	Want bool
}

// IntervalCases is intervalCases with exported fields.
var IntervalCases = func() []IntervalCase {
	out := make([]IntervalCase, len(intervalCases))
	for i, c := range intervalCases {
		out[i] = IntervalCase{Term: c.term, Want: c.want}
	}
	return out
}()

// NewMixedQueryForTest is newMixedQuery, for the external mixed-query tests.
var NewMixedQueryForTest = newMixedQuery
