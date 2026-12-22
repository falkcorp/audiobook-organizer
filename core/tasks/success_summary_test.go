// file: core/tasks/success_summary_test.go
// guid: 2963b764-8309-4c32-bfbb-73575e112153

package tasks

import (
	"context"
	"errors"
	"testing"
)

type summaryHost struct {
	RunHost
	ctx   context.Context
	notes []string
}

func (h *summaryHost) Context() context.Context { return h.ctx }
func (h *summaryHost) Note(msg string)          { h.notes = append(h.notes, msg) }

func TestSuccessSummaryAfterCleanup(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		cancel bool
		want   string
	}{
		{"success", nil, false, "complete: 3 books updated"},
		{"cleanup failed", errors.New("cleanup"), false, ""},
		{"yield", ErrContinueInPlace, false, ""},
		{"canceled", nil, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			h := &summaryHost{ctx: ctx}
			r := eraseTask("test.summary", TaskSpec[struct{}, struct{}]{Run: func(rc *RC, _ struct{}) (struct{}, error) {
				rc.SuccessSummary("3 books updated")
				if tc.cancel {
					cancel()
				}
				if len(h.notes) != 0 {
					t.Fatal("summary published before cleanup")
				}
				return struct{}{}, tc.err
			}})
			_, err := r.task.Run(NewRC(h), struct{}{})
			if !errors.Is(err, tc.err) {
				t.Fatalf("unexpected error %v", err)
			}
			if tc.want == "" && len(h.notes) != 0 || tc.want != "" && (len(h.notes) != 1 || h.notes[0] != tc.want) {
				t.Errorf("notes %q, want %q", h.notes, tc.want)
			}
		})
	}
}
