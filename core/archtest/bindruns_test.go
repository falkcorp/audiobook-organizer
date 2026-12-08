// file: core/archtest/bindruns_test.go
// version: 0.1.0
// guid: e4a71c85-2b09-4d36-9f58-c13d7a0b6e94
// last-edited: 2026-11-28

package archtest

import (
	"reflect"
	"testing"
)

func TestBindRunsRefs(t *testing.T) {
	const bad = "BindRuns argument is not executor.OutboxRuns(...)"
	cases := []struct {
		name string
		src  string
		want []string
	}{
		{"the minted handle inline", `package k
func f(x X) { ko.ob.BindRuns(executor.OutboxRuns(x)) }`, nil},
		{"a minted handle through a variable", `package k
func f(x X) {
	r, err := executor.OutboxRuns(x)
	_ = err
	ko.ob.BindRuns(r)
}`, nil},
		{"a minted handle through var", `package k
var r = executor.OutboxRuns(x)
func f() { ko.ob.BindRuns(r) }`, nil},
		{"the raw executor", `package k
func f(x X) { ko.ob.BindRuns(x) }`, []string{"2: " + bad}},
		{"a variable that is not minted", `package k
func f(x X) {
	r := wrap(x)
	ko.ob.BindRuns(r)
}`, []string{"4: " + bad}},
		{"a call of something else", `package k
func f(x X) { ko.ob.BindRuns(executor.ScheduleStager(x)) }`, []string{"2: " + bad}},
		{"no argument", `package k
func f() { ko.ob.BindRuns() }`, []string{"2: BindRuns with 0 arguments"}},
		{"declaring the method is not a call", `package k
func (o *Outbox) BindRuns(r Runs) { o.runs.Store(r) }`, nil},
		{"an unrelated call", `package k
func f() { ko.ob.Bind(x) }`, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := bindRunsRefs("x.go", tc.src)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("refs = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestBindRunsOnlyFromOutboxRuns is ordering promise #27 over core: every
// non-test BindRuns call binds executor.OutboxRuns(...). It passes with no caller
// at all (the kernel binds none until the events flip) and fails the moment a raw
// executor is bound.
func TestBindRunsOnlyFromOutboxRuns(t *testing.T) {
	got, err := BindRunsCallers(coreRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) > 0 {
		t.Errorf("BindRuns bound to something other than executor.OutboxRuns (the relay's nudge would be refused as a system actor with no origin):\n  %v", got)
	}
}
