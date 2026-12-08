// file: internal/operations/runcap/runcap_test.go
// version: 1.0.0
// guid: acd73478-7450-4a12-8075-8680911a9efc
// last-edited: 2026-12-08

package runcap

import (
	"encoding/json"
	"errors"
	"sync"
	"testing"
)

func TestFromParams_UnchangedWithoutTheKey(t *testing.T) {
	for _, raw := range []string{``, `null`, `[1]`, `{"limit":3,"limit":4}`, `{"apply":true}`} {
		n, rest, err := FromParams(json.RawMessage(raw))
		if err != nil || n != 0 || string(rest) != raw {
			t.Fatalf("%q: got %d %q %v, want it back unchanged", raw, n, rest, err)
		}
	}
}

func TestFromParams_TakesTheKeyOutAndKeepsDuplicates(t *testing.T) {
	n, rest, err := FromParams(json.RawMessage(`{"limit":3,"run_cap_applied":2,"limit":4}`))
	if err != nil || n != 2 {
		t.Fatalf("got %d %v", n, err)
	}
	if string(rest) != `{"limit":3,"limit":4}` {
		t.Fatalf("rest = %s: the duplicate must survive for the strict decoder", rest)
	}
	if _, _, err := FromParams(json.RawMessage(`{"run_cap_applied":-1}`)); err == nil {
		t.Fatal("a negative count must be refused")
	}
	if _, _, err := FromParams(json.RawMessage(`{"run_cap_applied":"x"}`)); err == nil {
		t.Fatal("a non-number must be refused")
	}
	n, rest, err = FromParams(json.RawMessage(`{"RUN_CAP_APPLIED":5}`))
	if err != nil || n != 5 || string(rest) != `{}` {
		t.Fatalf("case-variant key: got %d %s %v", n, rest, err)
	}
}

// The hazard: an attempt spends part of the cap, is interrupted, and the resume
// must get only what is left. The checkpoint goes through the same JSON a HEAD
// resume merges into params.
func TestBudget_ResumeGetsOnlyTheRest(t *testing.T) {
	var saved []byte
	save := func(v any) error {
		b, err := json.Marshal(v)
		saved = b
		return err
	}
	b := Resume{Save: save}.Budget(5)
	for range 3 {
		if err := b.Take(); err != nil {
			t.Fatal(err)
		}
	}
	// "restart": the registry merges the checkpoint into params.
	n, _, err := FromParams(saved)
	if err != nil || n != 3 {
		t.Fatalf("checkpoint %s read back as %d %v", saved, n, err)
	}
	r := Resume{Applied: n, Save: save}.Budget(5)
	if !r.Resumed() {
		t.Fatal("a resume after spent slots must say so")
	}
	if left, unl := r.Remaining(); unl || left != 2 {
		t.Fatalf("remaining = %d %v, want 2", left, unl)
	}
	took := 0
	for r.Take() == nil {
		took++
	}
	if took != 2 || !r.Exhausted() {
		t.Fatalf("resume took %d, want 2", took)
	}
	if !errors.Is(r.Take(), ErrExhausted) {
		t.Fatal("Take on a spent cap must be ErrExhausted")
	}
}

func TestBudget_NoCapSavesOncePerAttempt(t *testing.T) {
	saves := 0
	b := Resume{Save: func(any) error { saves++; return nil }}.Budget(0)
	for range 10 {
		if err := b.Take(); err != nil {
			t.Fatal(err)
		}
	}
	if saves != 1 {
		t.Fatalf("saves = %d, want 1", saves)
	}
	if _, unl := b.Remaining(); !unl || b.Exhausted() {
		t.Fatal("no cap is never exhausted")
	}
}

func TestBudget_SaveFailureFailsTheTake(t *testing.T) {
	b := Resume{Save: func(any) error { return errors.New("disk") }}.Budget(3)
	if b.IsExhausted(errors.New("disk")) {
		t.Fatal("not exhausted")
	}
	if err := b.Take(); err == nil || errors.Is(err, ErrExhausted) {
		t.Fatalf("got %v, want the save error", err)
	}
}

func TestBudget_ConcurrentTakesNeverOverspend(t *testing.T) {
	b := Resume{Applied: 1, Save: func(any) error { return nil }}.Budget(50)
	var wg sync.WaitGroup
	var mu sync.Mutex
	took := 0
	for range 16 {
		wg.Go(func() {
			for b.Take() == nil {
				mu.Lock()
				took++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if took != 49 || b.Applied() != 50 {
		t.Fatalf("took %d applied %d", took, b.Applied())
	}
}

func TestFromRestore(t *testing.T) {
	n, err := FromRestore(func(v any) (bool, error) {
		return true, json.Unmarshal([]byte(`{"run_cap_applied":4}`), v)
	})
	if err != nil || n != 4 {
		t.Fatalf("got %d %v", n, err)
	}
	n, err = FromRestore(func(any) (bool, error) { return false, nil })
	if err != nil || n != 0 {
		t.Fatalf("no checkpoint: got %d %v", n, err)
	}
}

func TestBudget_RefundGivesTheSlotBack(t *testing.T) {
	var last Checkpoint
	b := Resume{Applied: 1, Save: func(v any) error { last = v.(Checkpoint); return nil }}.Budget(3)
	if err := b.Take(); err != nil {
		t.Fatal(err)
	}
	if err := b.Refund(); err != nil {
		t.Fatal(err)
	}
	if b.Applied() != 1 || last.Applied != 1 {
		t.Fatalf("applied %d saved %d, want 1", b.Applied(), last.Applied)
	}
	// Never below what earlier attempts spent.
	if err := b.Refund(); err != nil || b.Applied() != 1 {
		t.Fatalf("refund below prior: %d %v", b.Applied(), err)
	}
	if !b.IsExhausted(ErrExhausted) {
		t.Fatal("IsExhausted")
	}
}

func TestBudget_NilIsNoCap(t *testing.T) {
	var b *Budget
	if b.Take() != nil || b.Refund() != nil || b.Exhausted() || b.Resumed() || b.Limit() != 0 || b.Prior() != 0 || b.Applied() != 0 {
		t.Fatal("a nil budget is no cap and saves nothing")
	}
	if _, unl := b.Remaining(); !unl {
		t.Fatal("nil budget is unlimited")
	}
}
