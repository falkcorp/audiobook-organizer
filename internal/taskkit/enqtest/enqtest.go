// file: internal/taskkit/enqtest/enqtest.go
// version: 0.1.0
// guid: 7d3e9a42-5b18-4c60-a1f7-0e4c82b6d953
// last-edited: 2026-11-28

// Package enqtest is the kit cell behind tasks.Common.Enqueues: it runs the body
// of each Task definition it is handed under a recording host and asserts that
// every kind the body enqueued is one the definition declares. The executor
// refuses a child of a system-started run that its parent does not declare, so
// an enqueue a body makes and its definition does not name fails at the
// schedule's tick and never under a person's start; this cell finds it in a
// test.
//
// WHAT IT CANNOT SEE. It sees only the enqueues a body makes with the inputs the
// recording host supplies: the definition's zero params, live mode, no writer,
// no stand-down, a child that always succeeds, and whatever dependencies the
// caller built the definition with. A body whose enqueue depends on something
// else (a flag the test did not set, rows its store does not hold, a writer or
// stand-down the host refuses, params a person would send, a child's failure)
// records nothing for that branch and the cell says nothing about it. The
// package therefore reports every declared kind the body never enqueued
// (Report.Unseen): each of those is a declaration this cell did not verify, and
// the caller names it with a hand-written pin (AssertUnseen), so a kind that
// relies on a pin is listed in the test and a new one cannot appear unlisted. A
// Batch or a Fixer is not run (its enqueues would be made from its source or its
// item function, which need the rows the host does not have): one that declares
// Enqueues is Unseen throughout, and one that declares none is not checked.
package enqtest

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/tasks/taskstest"
)

// bodyTimeout bounds a body that waits for something the host never supplies.
const bodyTimeout = 20 * time.Second

// T is the part of *testing.T the cell reports through, so its own test can run
// it against a recorder and assert what it fails on.
type T interface {
	Helper()
	Errorf(format string, args ...any)
}

// Report is what one Check found.
type Report struct {
	// Enqueued is, per definition that was run, the kinds its body enqueued, in
	// the order first enqueued.
	Enqueued map[tasks.Kind][]tasks.Kind
	// Ended is how each run body ended: nil when it returned without error, the
	// error or the recovered panic otherwise. A body that ended early may have
	// stopped before the enqueue the test is about.
	Ended map[tasks.Kind]error
	// Unseen is, per definition that declares Enqueues, the declared kinds its
	// body did not enqueue under this host: the declarations this cell did not
	// verify (see the package comment).
	Unseen map[tasks.Kind][]tasks.Kind
}

// Check runs the body of every Task definition in defs under a recording host
// and fails t, naming the definition and the kind, for each kind a body enqueued
// that its definition does not declare in Enqueues. It returns what it saw.
func Check(t T, defs ...tasks.Definition) Report {
	t.Helper()
	rep := Report{
		Enqueued: map[tasks.Kind][]tasks.Kind{},
		Ended:    map[tasks.Kind]error{},
		Unseen:   map[tasks.Kind][]tasks.Kind{},
	}
	for _, d := range defs {
		declared := tasks.CommonOf(d).Enqueues
		var seen []tasks.Kind
		if d.Shape() == tasks.ShapeTask {
			var err error
			seen, err = record(d)
			rep.Enqueued[d.Kind()] = seen
			rep.Ended[d.Kind()] = err
		}
		for _, k := range seen {
			if !slices.Contains(declared, k) {
				t.Errorf("%s enqueues %s and does not declare it in Enqueues: a run the system started would be refused it at the tick", d.Kind(), k)
			}
		}
		for _, k := range declared {
			if !slices.Contains(seen, k) {
				rep.Unseen[d.Kind()] = append(rep.Unseen[d.Kind()], k)
			}
		}
	}
	return rep
}

// AssertUnseen fails t unless the definitions whose declarations Check could not
// verify are exactly want (each a kind and the declared kinds the recording
// host never saw it enqueue), so the hand pin that covers each is named in the
// test and a declaration that loses its coverage is noticed.
func AssertUnseen(t T, rep Report, want map[tasks.Kind][]tasks.Kind) {
	t.Helper()
	for k, w := range want {
		got := slices.Clone(rep.Unseen[k])
		slices.Sort(got)
		w = slices.Clone(w)
		slices.Sort(w)
		if !slices.Equal(got, w) {
			t.Errorf("%s: unverified declarations %v, want %v (the cell now sees more, or less, of this body: move the pin or fix the list)", k, got, w)
		}
	}
	for k, got := range rep.Unseen {
		if _, ok := want[k]; !ok {
			t.Errorf("%s: declarations %v were not seen enqueued and have no named hand pin", k, got)
		}
	}
}

// record runs d's Task body under the recording host and returns the kinds it
// enqueued, with how the body ended.
func record(d tasks.Definition) (kinds []tasks.Kind, ended error) {
	r, ok := d.(interface {
		ExecutorRunners() (func(json.RawMessage) (any, error), *tasks.TaskSpec[any, json.RawMessage], *tasks.BatchSpec[any, any, json.RawMessage], *tasks.FixerSpec[any, any])
	})
	if !ok {
		return nil, fmt.Errorf("%T offers no runners", d)
	}
	decode, task, _, _ := r.ExecutorRunners()
	if task == nil || task.Run == nil {
		return nil, fmt.Errorf("%s has no task body", d.Kind())
	}
	params, err := decode(nil)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), bodyTimeout)
	defer cancel()
	h := &host{FakeRun: taskstest.NewFakeRun(ctx, d.Kind())}
	done := make(chan error, 1)
	go func() {
		defer func() {
			if p := recover(); p != nil {
				done <- fmt.Errorf("panic: %v", p)
			}
		}()
		_, err := task.Run(tasks.NewRC(h), params)
		done <- err
	}()
	select {
	case ended = <-done:
	case <-ctx.Done():
		ended = fmt.Errorf("the body did not return within %s", bodyTimeout)
	}
	return h.enqueued(), ended
}

// host is a FakeRun that records what the body enqueues and lets every child
// succeed at once.
type host struct {
	*taskstest.FakeRun
	mu   sync.Mutex
	seen []tasks.Kind
	n    int
}

func (h *host) Enqueue(k tasks.Kind, _ any, _ ...tasks.StartOption) (tasks.RunRef, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !slices.Contains(h.seen, k) {
		h.seen = append(h.seen, k)
	}
	h.n++
	return tasks.RunRef{ID: tasks.RunID(string(k) + "#" + strconv.Itoa(h.n))}, nil
}

func (h *host) Await(tasks.RunRef) (tasks.Outcome, error) {
	return tasks.Outcome{State: tasks.StateSucceeded}, nil
}

func (h *host) enqueued() []tasks.Kind {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.seen)
}
