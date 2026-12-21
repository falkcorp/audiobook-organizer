// file: internal/plugins/maintenance/fix_groups.go
// guid: daf2e0ea-cba0-448e-83d4-0a909d980287

package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/fixgroups"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

// The grouped fix operations (books.fix.<group>): one kind per group of
// internal/fixgroups, which runs the group's members as child runs, one after
// another, in the table's order. Design:
// docs/plans/2026-12-21-grouped-fix-operations.md.
//
// A Preview run of the group is "Check": every chosen member runs as a
// preview. A Live run is "Fix": every chosen member runs live, except a
// Repairs-lane fixer, which only plans. A fixer's apply needs a person's
// approval of its rows (the kernel's Approve, acting as that person), which a
// run body cannot give, so a Fix run leaves each fixer's plan for the person
// to approve from the group's result. That is also what keeps a scheduled or
// API-key run from applying a fixer's rows unseen.
//
// The group itself writes nothing (ReadOnly): its members hold their own
// locks, so the group adds no wait to the library scan beyond theirs.

// fixGroupYieldMargin is how close to its attempt's deadline a group run stops
// waiting on a member and yields (re-queued in place, it re-attaches).
const fixGroupYieldMargin = 5 * time.Minute

// FixGroupParams is a group run's params.
type FixGroupParams struct {
	// Members are the kinds to run; empty runs the group's defaults for the
	// run's mode (fixgroups.Group.Defaults). Any order: they run in the group's.
	Members []string `json:"members,omitempty"`
}

// The states of a member in a group's result.
const (
	FixMemberSucceeded = "succeeded"
	// FixMemberPlanned: a Repairs-lane fixer planned its rows; they wait for a
	// person's approval (Repairs lane, or the group card's apply action).
	FixMemberPlanned  = "planned"
	FixMemberFailed   = "failed"
	FixMemberCanceled = "canceled"
	// FixMemberNoPreview: the member writes only in a live run and has no
	// preview, so a Check run cannot show what it would do.
	FixMemberNoPreview = "no_preview"
	// FixMemberNotStarted: the member could not be started (not permitted,
	// refused at start); Error says why.
	FixMemberNotStarted = "not_started"
)

// FixMemberResult is one member's line in a group run's result.
type FixMemberResult struct {
	Kind  string `json:"kind"`
	RunID string `json:"run_id,omitempty"`
	State string `json:"state"`
	Error string `json:"error,omitempty"`
}

// FixGroupResult is a group run's result.
type FixGroupResult struct {
	Group   string            `json:"group"`
	Mode    string            `json:"mode"` // "check" or "fix"
	Members []FixMemberResult `json:"members"`
}

// RunSummary is the line shown under the finished run.
func (r FixGroupResult) RunSummary() string {
	n := map[string]int{}
	for _, m := range r.Members {
		n[m.State]++
	}
	parts := []string{fmt.Sprintf("%d of %d steps ran", n[FixMemberSucceeded]+n[FixMemberPlanned], len(r.Members))}
	if c := n[FixMemberPlanned]; c > 0 {
		parts = append(parts, fmt.Sprintf("%d fixer plans to review", c))
	}
	if c := n[FixMemberNoPreview]; c > 0 {
		parts = append(parts, fmt.Sprintf("%d have no preview", c))
	}
	if c := n[FixMemberFailed] + n[FixMemberNotStarted] + n[FixMemberCanceled]; c > 0 {
		parts = append(parts, fmt.Sprintf("%d failed", c))
	}
	return strings.Join(parts, ", ")
}

// fixGroupCheckpoint is saved after every member and at a yield.
type fixGroupCheckpoint struct {
	Done     []FixMemberResult `json:"done"`
	InFlight *FixMemberResult  `json:"in_flight,omitempty"`
	// Steps only grows: two per member, plus one per re-attach, so an attempt
	// that only re-attaches still reports progress past where it started (the
	// kernel's proof for a continue-in-place).
	Steps int `json:"steps"`
}

// fixGroupEnv is what the core needs from its run.
type fixGroupEnv struct {
	Live bool
	// Enqueue starts member kind as a child; plan forces a Preview start (a
	// Repairs-lane fixer's plan), otherwise the child takes the group's mode.
	Enqueue func(kind string, plan bool) (runID string, err error)
	// Await blocks until the child ends or ctx ends.
	Await      func(ctx context.Context, runID string) (tasks.Outcome, error)
	Checkpoint func(v any) error
	Restore    func(v any) (bool, error)
	Progress   func(done, total int, msg string)
	Log        func(msg string)
	// Deadline is the attempt's deadline; zero means none.
	Deadline func() time.Time
	Now      func() time.Time
}

// fixGroupMembers resolves a run's members: the requested ones (each must be a
// startable member of g) or g's defaults for the mode, in g's order.
func fixGroupMembers(g fixgroups.Group, p FixGroupParams, live bool) ([]string, error) {
	if len(p.Members) == 0 {
		out := g.Defaults(live)
		if len(out) == 0 {
			return nil, fmt.Errorf("%s: no member runs by default", g.Kind())
		}
		return out, nil
	}
	want := map[string]bool{}
	for _, k := range p.Members {
		m, ok := g.Member(k)
		switch {
		case !ok:
			return nil, fmt.Errorf("%s: %q is not a member of this group", g.Kind(), k)
		case m.NeedsInput != "":
			return nil, fmt.Errorf("%s: %s cannot run from the group: %s", g.Kind(), k, m.NeedsInput)
		case m.Held != "":
			return nil, fmt.Errorf("%s: %s is held: %s", g.Kind(), k, m.Held)
		}
		want[k] = true
	}
	var out []string
	for _, m := range g.Members {
		if want[m.Kind] {
			out = append(out, m.Kind)
		}
	}
	return out, nil
}

func isFixerKind(kind string) bool { return strings.HasPrefix(kind, repairs.KindPrefix) }

// errNoPreviewText is the refusal every live-only maintenance shell gives a
// Preview run ("<kind>: preview not supported; start with mode live").
const errNoPreviewText = "preview not supported"

// memberOutcome maps a child's outcome to its line.
func memberOutcome(kind, runID string, out tasks.Outcome, live bool) FixMemberResult {
	r := FixMemberResult{Kind: kind, RunID: runID, Error: out.Err}
	switch out.State {
	case tasks.StateSucceeded:
		r.State = FixMemberSucceeded
		if isFixerKind(kind) {
			r.State = FixMemberPlanned
		}
	case tasks.StateCanceled:
		r.State = FixMemberCanceled
	default:
		r.State = FixMemberFailed
		if !live && strings.Contains(out.Err, errNoPreviewText) {
			r.State = FixMemberNoPreview
		}
	}
	return r
}

// fixGroupCore runs members in order. One member failing does not stop the
// others. It returns tasks.ErrContinueInPlace (after a checkpoint) when the
// attempt's deadline nears while members remain.
func fixGroupCore(ctx context.Context, env fixGroupEnv, g fixgroups.Group, members []string) (FixGroupResult, error) {
	res := FixGroupResult{Group: string(g.ID), Mode: "check"}
	if env.Live {
		res.Mode = "fix"
	}
	var cp fixGroupCheckpoint
	if env.Restore != nil {
		if _, err := env.Restore(&cp); err != nil {
			return res, fmt.Errorf("restore %s checkpoint: %w", g.Kind(), err)
		}
	}
	done := map[string]bool{}
	for _, d := range cp.Done {
		done[d.Kind] = true
	}
	total := 2 * len(members)
	report := func(msg string, advance int) {
		cp.Steps += advance
		env.Progress(cp.Steps, max(total, cp.Steps), msg)
	}
	save := func() error {
		if env.Checkpoint == nil {
			return nil
		}
		if err := env.Checkpoint(cp); err != nil {
			return fmt.Errorf("checkpoint %s: %w", g.Kind(), err)
		}
		return nil
	}
	nearDeadline := func() bool {
		if env.Deadline == nil {
			return false
		}
		dl := env.Deadline()
		return !dl.IsZero() && dl.Sub(env.Now()) < fixGroupYieldMargin
	}
	finishedThisAttempt := 0
	report(fmt.Sprintf("%s: %d steps", g.Title, len(members)), 0)

	for i, kind := range members {
		if done[kind] {
			continue
		}
		if err := ctx.Err(); err != nil {
			return res, err
		}
		reattach := cp.InFlight != nil && cp.InFlight.Kind == kind
		if !reattach && finishedThisAttempt > 0 && nearDeadline() {
			if err := save(); err != nil {
				return res, err
			}
			return res, tasks.ErrContinueInPlace
		}
		var runID string
		if reattach {
			runID = cp.InFlight.RunID
			report(fmt.Sprintf("Step %d/%d: waiting on %s again", i+1, len(members), kind), 1)
		} else {
			report(fmt.Sprintf("Step %d/%d: %s", i+1, len(members), kind), 1)
			id, err := env.Enqueue(kind, isFixerKind(kind))
			if err != nil {
				env.Log(fmt.Sprintf("%s: not started: %v", kind, err))
				cp.Done = append(cp.Done, FixMemberResult{Kind: kind, State: FixMemberNotStarted, Error: err.Error()})
				cp.InFlight = nil
				report("", 1)
				if err := save(); err != nil {
					return res, err
				}
				continue
			}
			runID = id
		}
		cp.InFlight = &FixMemberResult{Kind: kind, RunID: runID}
		if err := save(); err != nil {
			return res, err
		}

		waitCtx, cancel := ctx, context.CancelFunc(func() {})
		if env.Deadline != nil {
			if dl := env.Deadline(); !dl.IsZero() {
				waitCtx, cancel = context.WithDeadline(ctx, dl.Add(-fixGroupYieldMargin))
			}
		}
		out, err := env.Await(waitCtx, runID)
		cancel()
		if err != nil {
			if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
				// The attempt is about to end with the member still running:
				// yield and re-attach to it in the next attempt.
				if err := save(); err != nil {
					return res, err
				}
				return res, tasks.ErrContinueInPlace
			}
			if ctx.Err() != nil {
				return res, ctx.Err()
			}
			out = tasks.Outcome{State: tasks.StateFailed, Err: err.Error()}
		}
		line := memberOutcome(kind, runID, out, env.Live)
		env.Log(fmt.Sprintf("%s: %s", kind, line.State))
		cp.Done = append(cp.Done, line)
		cp.InFlight = nil
		finishedThisAttempt++
		report(fmt.Sprintf("Step %d/%d: %s %s", i+1, len(members), kind, line.State), 1)
		if err := save(); err != nil {
			return res, err
		}
	}
	res.Members = cp.Done
	return res, nil
}

// fixGroupKinds is one definition per group.
func fixGroupKinds(sched func(tasks.Kind) *tasks.Schedule) []tasks.Definition {
	var out []tasks.Definition
	for _, g := range fixgroups.Groups() {
		out = append(out, fixGroupKind(g, sched))
	}
	return out
}

func fixGroupKind(g fixgroups.Group, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	kind := tasks.Kind(g.Kind())
	c := t6g6Common(kind, sched)
	// A group starts members gated on books:scan, books:edit (Repairs-lane
	// fixers) and settings.manage, so its own start needs all of them: the
	// kernel would refuse a child the starter does not hold, and the books
	// start co-requirement check wants the parent to cover every child.
	c.Perms.Start = rbac.AllOf(append(slices.Clone(t6g6SettingsManageScopes), "books:scan", "books:edit")...)
	c.Title = g.Title
	c.Help = g.Summary + " Check previews every step; Fix runs the steps in order and leaves fixer plans for you to approve."
	c.Effects = tasks.ReadOnly()
	c.Resume = tasks.ResumeContinue
	c.Priority = tasks.PriorityNormal
	c.ConcurrencyKey = tasks.Key(kind)
	c.Timeout = tasks.MaxTimeout
	for _, m := range g.Members {
		if m.NeedsInput == "" && m.Held == "" {
			c.Enqueues = append(c.Enqueues, tasks.Kind(m.Kind))
		}
	}
	return tasks.Task(kind, tasks.TaskSpec[FixGroupParams, FixGroupResult]{
		Common: c,
		Run: func(rc *tasks.RC, p FixGroupParams) (FixGroupResult, error) {
			live := rc.Mode() == tasks.ModeLive
			members, err := fixGroupMembers(g, p, live)
			if err != nil {
				return FixGroupResult{}, err
			}
			env := fixGroupEnv{
				Live: live,
				Enqueue: func(k string, plan bool) (string, error) {
					var opts []tasks.StartOption
					if plan {
						opts = append(opts, func(r *tasks.StartRequest) { r.Mode = tasks.ModeRequestPreview })
					}
					ref, err := rc.Enqueue(tasks.Kind(k), json.RawMessage("{}"), opts...)
					return string(ref.ID), err
				},
				Await:      fixGroupAwait(rc),
				Checkpoint: rc.Checkpoint,
				Restore:    rc.Restore,
				Progress: func(done, total int, msg string) {
					rc.Progress().Update(int64(done), tasks.Known(int64(total)), msg)
				},
				Log:      func(msg string) { rc.Log().Info(msg) },
				Deadline: rc.Deadline,
				Now:      time.Now,
			}
			return fixGroupCore(rc.Context(), env, g, members)
		},
	})
}

// fixGroupAwait is rc.Await bounded by ctx: rc.Await takes no context, so it
// runs in its own goroutine and ctx ends the wait without ending the child
// (the kernel keeps this run alive while the child is).
func fixGroupAwait(rc *tasks.RC) func(ctx context.Context, runID string) (tasks.Outcome, error) {
	return func(ctx context.Context, runID string) (tasks.Outcome, error) {
		type awaited struct {
			out tasks.Outcome
			err error
		}
		ch := make(chan awaited, 1)
		go func() {
			defer func() {
				if r := recover(); r != nil {
					ch <- awaited{err: fmt.Errorf("await %s panicked: %v", runID, r)}
				}
			}()
			out, err := rc.Await(tasks.RunRef{ID: tasks.RunID(runID)})
			ch <- awaited{out, err}
		}()
		select {
		case a := <-ch:
			return a.out, a.err
		case <-ctx.Done():
			return tasks.Outcome{}, ctx.Err()
		}
	}
}
