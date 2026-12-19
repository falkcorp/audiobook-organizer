// file: internal/server/rename_decision_native_pool_test.go
// guid: c27a9e41-3d86-4f50-b1e7-58a0d4c6f913

package server

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/tasks/taskstest"

	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
)

// The native pool derives each item's context from the run's, so a value a core
// put on a context of its own before it looped (the run's rename decision) was
// lost to every item: an apply the caller may not rename would have renamed by
// policy. Captured INSIDE an item, which is where the apply path reads it; a
// capture at the core's own level proves nothing about the items.
func TestT7NativeItems_ItemsSeeTheCoresContextValues(t *testing.T) {
	for _, decision := range []bool{false, true} {
		h := &t7Host{FakeRun: taskstest.NewFakeRun(context.Background(), "books.test.items"), mode: tasks.ModeLive}
		rc := tasks.NewRC(h)
		items := t7NativeItems(rc, tasks.Fixed(4, "test"))

		var mu sync.Mutex
		seen := map[int][2]bool{}
		coreCtx := metafetch.WithRename(context.Background(), decision)
		err := items(coreCtx, 12, t7ItemsOptions{}, func(ctx context.Context, i int) error {
			allowed, decided := metafetch.RenameDecision(ctx)
			mu.Lock()
			seen[i] = [2]bool{allowed, decided}
			mu.Unlock()
			return nil
		})
		require.NoError(t, err)
		require.Len(t, seen, 12)
		for i, got := range seen {
			require.Equal(t, [2]bool{decision, true}, got, "item %d did not see the run's rename decision %v", i, decision)
		}
	}
}

// A run that carries no decision (a system run) leaves its items undecided.
func TestT7NativeItems_NoDecisionStaysUndecided(t *testing.T) {
	h := &t7Host{FakeRun: taskstest.NewFakeRun(context.Background(), "books.test.items"), mode: tasks.ModeLive}
	items := t7NativeItems(tasks.NewRC(h), tasks.Fixed(2, "test"))
	err := items(context.Background(), 3, t7ItemsOptions{}, func(ctx context.Context, i int) error {
		_, decided := metafetch.RenameDecision(ctx)
		require.False(t, decided)
		return nil
	})
	require.NoError(t, err)
}

// The item's own context still wins where it carries a key: the pool's
// per-item values must not be shadowed by the enclosing loop's.
func TestT7ItemCtx_ItemValueWinsOverTheCores(t *testing.T) {
	type k struct{}
	item := context.WithValue(context.Background(), k{}, "item")
	core := context.WithValue(context.Background(), k{}, "core")
	require.Equal(t, "item", t7ItemCtx{Context: item, values: core}.Value(k{}))
	require.Equal(t, "core", t7ItemCtx{Context: context.Background(), values: core}.Value(k{}))
	require.Nil(t, t7ItemCtx{Context: context.Background(), values: context.Background()}.Value(k{}))
}

// A resumed batch apply keeps the first run's rename decision: the checkpoint
// carries it, and the overlay applies it over the params the run was resumed
// with. Without it a resume could re-read a flipped value out of the merged
// params (the registry's map round trip) and rename books the first attempt
// had not.
func TestBatchApplyCheckpoint_CarriesTheRenameDecision(t *testing.T) {
	yes, no := true, false
	for _, tc := range []struct {
		name   string
		stored *bool
		resume *bool // what the params the run is resumed with say
		want   *bool
	}{
		{"tags only stays tags only", &no, &yes, &no},
		{"a rename stays a rename", &yes, &no, &yes},
		{"no decision leaves the params alone", nil, &yes, &yes},
		{"no decision, none in the params", nil, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ck := batchApplyCheckpointState([]string{"a", "b", "c"}, true, 3, 1, nil, nil, "", tc.stored)
			if tc.stored == nil {
				require.Nil(t, ck.Rename)
			} else {
				require.NotNil(t, ck.Rename)
				require.Equal(t, *tc.stored, *ck.Rename)
			}

			// through the JSON it is stored as, as a restart reads it
			raw, err := json.Marshal(ck)
			require.NoError(t, err)
			var back batchApplyOpParams
			require.NoError(t, json.Unmarshal(raw, &back))

			got := batchApplyOverlay(batchApplyOpParams{BookIDs: []string{"a", "b", "c"}, Rename: tc.resume}, back)
			if tc.want == nil {
				require.Nil(t, got.Rename)
			} else {
				require.NotNil(t, got.Rename)
				require.Equal(t, *tc.want, *got.Rename)
			}
		})
	}
}

// ── the batch apply core on the native pool ─────────────────────────────────

// batchApplyCtxProbe is a batchApplyWriter whose Apply records the rename
// decision on the context the apply path receives, per book.
type batchApplyCtxProbe struct {
	mu          sync.Mutex
	seen        map[string][2]bool
	writes      []string
	writeErrors map[string]error
	held        bool
	badOrder    bool
}

func (p *batchApplyCtxProbe) Ready() error { return nil }

func (p *batchApplyCtxProbe) OpenBatchApply(context.Context) (batchApplyRun, error) {
	return p, nil
}

func (p *batchApplyCtxProbe) Unreadable() int { return 0 }

func (p *batchApplyCtxProbe) Skip(string, *metafetch.CandidatePin) (applyRefusalRecord, bool, bool) {
	return applyRefusalRecord{}, false, false
}

func (p *batchApplyCtxProbe) Apply(ctx context.Context, id string, _ batchApplyArgs) applyOutcome {
	allowed, decided := metafetch.RenameDecision(ctx)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.seen[id] = [2]bool{allowed, decided}
	if id == "refused" {
		return applyOutcome{Reason: applySkipNoCachedCandidates}
	}
	return applyOutcome{Applied: true}
}

// The apply path reads the run's rename decision off the context its item
// receives. batchApplyCore sets it on a context of its own, so on the native
// pool it reached the items only through t7NativeItems: a withheld rename was
// lost per item and the apply renamed by policy. This runs the core itself on
// the native pool and reads the decision inside each item's Apply.
func TestBatchApplyCore_NativePoolItemsSeeTheRunsRenameDecision(t *testing.T) {
	withBulkApplyCapServer(t, 100)
	yes, no := true, false
	for _, tc := range []struct {
		name        string
		rename      *bool
		wantAllowed bool
		wantDecided bool
	}{
		{"withheld", &no, false, true},
		{"allowed", &yes, true, true},
		{"system run", nil, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &t7Host{FakeRun: taskstest.NewFakeRun(context.Background(), "books.metadata.batch-apply-cached"), mode: tasks.ModeLive}
			rc := tasks.NewRC(h)
			probe := &batchApplyCtxProbe{seen: map[string][2]bool{}}
			env := batchApplyEnv{
				t7Env: t7Env{
					Live:       true,
					Log:        func(slog.Level, string, ...slog.Attr) {},
					Progress:   func(int, int, string) {},
					Canceled:   func() bool { return false },
					Touch:      func() {},
					Checkpoint: func(any) error { return nil },
					Items:      t7NativeItems(rc, tasks.Fixed(4, "test")),
				},
				Writer: probe,
				StandDown: func(context.Context, string) (t7Hold, error) {
					return t7Hold{Finish: func(err error) error { return err }}, nil
				},
			}
			ids := []string{"b1", "b2", "b3", "b4", "b5", "b6", "b7", "b8"}
			require.NoError(t, batchApplyCore(context.Background(), batchApplyOpParams{BookIDs: ids, Rename: tc.rename}, env))
			require.Len(t, probe.seen, len(ids), "every book reached Apply")
			for id, got := range probe.seen {
				require.Equal(t, [2]bool{tc.wantAllowed, tc.wantDecided}, got, "book %s: (allowed, decided) inside the item", id)
			}
		})
	}
}

func (p *batchApplyCtxProbe) WriteFiles(_ context.Context, id string, _ func() error, _ *metafetch.ApplyPhaseTimings) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.held || (id != "resume" && len(p.seen) != 3) {
		p.badOrder = true
	}
	p.writes = append(p.writes, id)
	return p.writeErrors[id]
}

func TestBatchApplyCore_SaveBeforeFiles(t *testing.T) {
	withBulkApplyCapServer(t, 100)
	for _, resume := range []bool{false, true} {
		probe := &batchApplyCtxProbe{seen: map[string][2]bool{}}
		holds := 0
		h := &t7Host{FakeRun: taskstest.NewFakeRun(context.Background(), "books.metadata.batch-apply-cached"), mode: tasks.ModeLive}
		env := batchApplyEnv{t7Env: t7Env{Live: true, Log: func(slog.Level, string, ...slog.Attr) {}, Progress: func(int, int, string) {}, Canceled: func() bool { return false }, Touch: func() {}, Checkpoint: func(any) error { return nil }, Items: t7NativeItems(tasks.NewRC(h), tasks.Fixed(4, "test"))}, Writer: probe, StandDown: func(context.Context, string) (t7Hold, error) {
			holds++
			probe.held = true
			return t7Hold{Finish: func(err error) error { probe.held = false; return err }}, nil
		}}
		params := batchApplyOpParams{WriteBack: true, BookIDs: []string{"a", "refused", "b"}}
		if resume {
			params = batchApplyOverlay(params, batchApplyOpParams{WriteBack: true, OriginalTotal: 1, WriteBackOwed: []string{"resume"}})
		}
		require.NoError(t, batchApplyCore(context.Background(), params, env))
		require.Equal(t, 1, holds)
		require.False(t, probe.held)
		require.False(t, probe.badOrder)
		if resume {
			require.Empty(t, probe.seen)
			require.Equal(t, []string{"resume"}, probe.writes)
		} else {
			require.ElementsMatch(t, []string{"a", "b"}, probe.writes)
		}
	}
}

func TestBatchApplyCore_WriteBackFailures(t *testing.T) {
	withBulkApplyCapServer(t, 100)
	var result batchApplyResult
	var summary string
	probe := &batchApplyCtxProbe{seen: map[string][2]bool{}}
	holds := 0
	h := &t7Host{FakeRun: taskstest.NewFakeRun(context.Background(), "books.metadata.batch-apply-cached"), mode: tasks.ModeLive}
	env := batchApplyEnv{t7Env: t7Env{Live: true, Log: func(slog.Level, string, ...slog.Attr) {}, Progress: func(_, _ int, msg string) { summary = msg }, Canceled: func() bool { return false }, Touch: func() {}, Checkpoint: func(any) error { return nil }, Items: t7NativeItems(tasks.NewRC(h), tasks.Fixed(4, "test"))}, Writer: probe, StandDown: func(context.Context, string) (t7Hold, error) {
		holds++
		probe.held = true
		return t7Hold{Finish: func(err error) error { probe.held = false; return err }}, nil
	}}
	params := batchApplyOpParams{WriteBack: true, BookIDs: []string{"a", "c", "b"}}

	env.Result = &result
	probe.writeErrors = map[string]error{"a": metafetch.ErrBookRetired, "b": context.DeadlineExceeded, "c": context.DeadlineExceeded}
	require.NoError(t, batchApplyCore(context.Background(), params, env))
	require.Equal(t, map[string]int{"timeout": 2}, result.WriteBackFailures)
	require.Contains(t, summary, "retired 1,")
	require.Contains(t, summary, "write-back failed 2,")
}
