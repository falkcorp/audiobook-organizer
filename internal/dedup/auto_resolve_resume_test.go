// file: internal/dedup/auto_resolve_resume_test.go
// version: 1.0.0
// guid: 516e7407-2078-4e08-a249-85c9087728a3
// last-edited: 2026-12-08

package dedup

import (
	"context"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/dedup/unified"
	"github.com/falkcorp/audiobook-organizer/internal/operations/runcap"
)

// An apply run of max_merges=2 that merged one pair and was interrupted resumes
// with the one merge it spent: the resumed pass merges ONE more pair, not two,
// though three eligible pairs remain. Before the fix a resumed run restarted
// the cap and merged up to max_merges again.
func TestAutoResolveCertain_ResumeSpendsOnlyWhatTheCapHasLeft(t *testing.T) {
	engine, store, es := setupRealStoreEngine(t)
	prev := config.Get().Dedup.AutoResolveEnabled
	config.SetForTest(func(c *config.Config) { c.Dedup.AutoResolveEnabled = true })
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { c.Dedup.AutoResolveEnabled = prev }) })

	for _, id := range []string{"RA", "RB", "RC", "RD", "RE", "RF"} {
		if _, err := store.CreateBook(arPlausibleBook(id, "Dup Title "+id)); err != nil {
			t.Fatalf("CreateBook %s: %v", id, err)
		}
	}
	mustSeed(t, es, "RA", "RB", unified.BandCertain, unified.SigExactFile, unified.SigISBNASIN)
	mustSeed(t, es, "RC", "RD", unified.BandCertain, unified.SigExactAcoustID, unified.SigMetaSrcHash)
	mustSeed(t, es, "RE", "RF", unified.BandCertain, unified.SigExactFile, unified.SigMetaSrcHash)

	var saved []runcap.Checkpoint
	budget := runcap.Resume{Applied: 1, Save: func(v any) error {
		saved = append(saved, v.(runcap.Checkpoint))
		return nil
	}}.Budget(AutoResolveMaxMerges(2))

	res, err := engine.AutoResolveCertain(context.Background(), true, 2, 50, budget)
	if err != nil {
		t.Fatalf("AutoResolveCertain: %v", err)
	}
	if res.Merged != 1 {
		t.Fatalf("Merged = %d, want 1 (cap 2, 1 spent before the restart)", res.Merged)
	}
	if res.SkippedCap != 2 {
		t.Fatalf("SkippedCap = %d, want 2", res.SkippedCap)
	}
	if len(saved) == 0 || saved[len(saved)-1].Applied != 2 {
		t.Fatalf("checkpoints = %+v, want the last at 2", saved)
	}
	// A further resume has nothing left.
	again := runcap.Resume{Applied: 2}.Budget(2)
	res, err = engine.AutoResolveCertain(context.Background(), true, 2, 50, again)
	if err != nil || res.Merged != 0 {
		t.Fatalf("second resume merged %d (%v), want 0", res.Merged, err)
	}
}

func TestAutoResolveMaxMerges(t *testing.T) {
	if AutoResolveMaxMerges(0) != autoResolveMaxMergesDefault || AutoResolveMaxMerges(-3) != autoResolveMaxMergesDefault || AutoResolveMaxMerges(7) != 7 {
		t.Fatal("AutoResolveMaxMerges must resolve <= 0 to the engine default")
	}
}
