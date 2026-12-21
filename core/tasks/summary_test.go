// file: core/tasks/summary_test.go
// guid: 29a7ae56-5763-40a4-8320-83d96e9e4d62

package tasks_test

import (
	"testing"
	"time"

	"github.com/falkcorp/mediacore/tasks"
)

type plainResult struct {
	MatchedWritten int64          `json:"matched_written"`
	NoMatch        int            `json:"no_match,omitempty"`
	Errors         int            `json:"-"`
	Hidden         int            `summary:"-"`
	Elapsed        time.Duration  `json:"elapsed"`
	Note           string         `json:"note"`
	Reasons        map[string]int `json:"reasons"`
}

type saysItself struct{ N int }

func (s saysItself) RunSummary() string { return " no update found " }

func TestResultSummary(t *testing.T) {
	for _, c := range []struct {
		name string
		r    any
		want string
	}{
		{"summarizer wins", saysItself{N: 3}, "no update found"},
		{"non-zero counts by json name", plainResult{MatchedWritten: 84, NoMatch: 3, Errors: 9, Hidden: 4, Elapsed: time.Second, Note: "x",
			Reasons: map[string]int{"title-mismatch": 2, "zero": 0}}, "matched written 84, no match 3, title mismatch 2"},
		{"all zero lists zeros", plainResult{}, "matched written 0, no match 0"},
		{"pointer", &plainResult{NoMatch: 1}, "no match 1"},
		{"nil pointer", (*plainResult)(nil), ""},
		{"no counts", struct{}{}, ""},
		{"string", "hello", ""},
		{"batch summary", tasks.Summary{Done: 5, Total: 6, Failed: 1, Counters: map[string]int64{"written": 4}}, "5 of 6 items done, 1 failed, written 4"},
		{"items result", tasks.ItemsResult{Done: 2, Skipped: 1}, "2 items done, 1 skipped"},
	} {
		if got := tasks.ResultSummary(c.r); got != c.want {
			t.Errorf("%s: ResultSummary = %q, want %q", c.name, got, c.want)
		}
	}
}
