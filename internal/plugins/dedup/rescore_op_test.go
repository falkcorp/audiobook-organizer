// file: internal/plugins/dedup/rescore_op_test.go
// version: 1.2.3
// guid: 6b3d90e7-4c21-4a58-8f07-1d92e5cb37a0
// last-edited: 2026-12-06

package dedup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/dedup/unified"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

// fakeOpRegistry records EnqueueOp calls so a test can assert WHAT the config
// sink queued instead of running the re-band inline.
type fakeOpRegistry struct {
	defs      []sdk.OperationDef
	enqueued  []string
	params    []any
	enqueueID string
	enqueueEr error
}

func (f *fakeOpRegistry) RegisterOp(def sdk.OperationDef) error {
	f.defs = append(f.defs, def)
	return nil
}

// startRescore is the fake's rescore starter (Plugin.SetRescoreStarter): it
// records the start as an enqueue of dedup.rescore with the run's params.
func (f *fakeOpRegistry) startRescore(ctx context.Context, raw json.RawMessage) (string, error) {
	var params rescoreNativeParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return "", err
	}
	return f.EnqueueOp(ctx, "dedup.rescore", params)
}

func (f *fakeOpRegistry) EnqueueOp(_ context.Context, defID string, params any, _ ...sdk.EnqueueOption) (string, error) {
	f.enqueued = append(f.enqueued, defID)
	f.params = append(f.params, params)
	return f.enqueueID, f.enqueueEr
}

// TestDedupScoreSink_SwapsLadderAndQueuesRescore is D4: the config PUT's sink
// must apply the ladder to the live engine SYNCHRONOUSLY (the engine has to
// score on what was just persisted) but must NOT re-band the backlog inline —
// on production's 27k pending rows that turned a config save into a
// minutes-long HTTP request holding no lock against a running dedup.full-scan.
// It queues dedup.rescore and hands back the op id.
//
// Mutation check: replace the EnqueueOp call with an inline
// engine.ReloadScoreConfig and this test fails — nothing is enqueued and no
// op id comes back.
func TestDedupScoreSink_SwapsLadderAndQueuesRescore(t *testing.T) {
	pebble := newPebbleForISBNIndexTest(t)
	es := database.NewEmbeddingStore(pebble.DB())
	p := newCalibratePlugin(t, pebble, es)
	reg := &fakeOpRegistry{enqueueID: "01JRESCOREOP"}
	p.SetRescoreStarter(reg.startRescore)

	cfg := unified.DefaultScoreConfig()
	cfg.BandCertainMin = 93

	opID, err := p.dedupScoreSink(context.Background(), cfg)
	if err != nil {
		t.Fatalf("dedupScoreSink: %v", err)
	}
	if opID != "01JRESCOREOP" {
		t.Errorf("op id = %q, want the queued op's id", opID)
	}
	if got := p.engine.ScoreConfig().BandCertainMin; got != 93 {
		t.Errorf("the live engine did not get the new ladder synchronously: band_certain_min = %v", got)
	}
	if len(reg.enqueued) != 1 || reg.enqueued[0] != "dedup.rescore" {
		t.Fatalf("expected exactly one dedup.rescore enqueue, got %v", reg.enqueued)
	}
	// The starter starts the run live (server: asin/rescore starters pass
	// tasks.ModeRequestLive); the params carry the audit reason.
	params, ok := reg.params[0].(rescoreNativeParams)
	if !ok || params.Reason == "" || params.LadderFingerprint == "" {
		t.Errorf("the re-band's params must carry the reason and the ladder fingerprint; params = %+v", reg.params[0])
	}
}

// TestDedupScoreSink_EnqueueFailureNamesTheRemedy: if the op cannot be queued
// the caller is told the ladder is live but the rows are not re-banded, and
// which endpoint finishes the job. Silence here is how a backlog keeps
// auto-resolving on the previous ladder.
func TestDedupScoreSink_EnqueueFailureNamesTheRemedy(t *testing.T) {
	pebble := newPebbleForISBNIndexTest(t)
	es := database.NewEmbeddingStore(pebble.DB())
	p := newCalibratePlugin(t, pebble, es)
	p.SetRescoreStarter((&fakeOpRegistry{enqueueEr: errors.New("queue closed")}).startRescore)

	_, err := p.dedupScoreSink(context.Background(), unified.DefaultScoreConfig())
	if err == nil {
		t.Fatal("sink returned nil error although the re-band could not be queued")
	}
	if !strings.Contains(err.Error(), "POST /api/v1/dedup/rescore") {
		t.Errorf("error must name the remedy endpoint, got: %v", err)
	}
}

// TestRescoreDef_SharesFullScanConcurrencyKey: the re-band writes the same
// candidate rows dedup.full-scan writes, so the two must be serialized by the
// dispatcher rather than racing on dedupRecKey.
//
// Mutation check: give rescoreDef its own ConcurrencyKey and this fails.
func TestRescoreDef_SharesFullScanConcurrencyKey(t *testing.T) {
	pebble := newPebbleForISBNIndexTest(t)
	es := database.NewEmbeddingStore(pebble.DB())
	p := newCalibratePlugin(t, pebble, es)

	def := p.rescoreDef()
	if def.ID != "dedup.rescore" {
		t.Fatalf("op id = %q", def.ID)
	}
	if got, want := def.ConcurrencyKey, p.fullScanDef().ConcurrencyKey; got != want {
		t.Errorf("dedup.rescore ConcurrencyKey = %q, want dedup.full-scan's %q so a re-band and a scan cannot write the same candidate rows at once", got, want)
	}
}

// TestLLMReviewDef_SerializesAgainstItself: dedup.llm-review declares
// CapLibraryWrite, so the dispatcher must never run two of it at once. It was
// the only write-declaring dedup op with no ConcurrencyKey, which let the
// scheduler start a second review while the first was mid-flight.
//
// Mutation check: delete the ConcurrencyKey line from llmReviewDef and this fails.
func TestLLMReviewDef_SerializesAgainstItself(t *testing.T) {
	pebble := newPebbleForISBNIndexTest(t)
	es := database.NewEmbeddingStore(pebble.DB())
	p := newCalibratePlugin(t, pebble, es)

	def := p.llmReviewDef()
	if def.ID != "dedup.llm-review" {
		t.Fatalf("op id = %q", def.ID)
	}
	if def.ConcurrencyKey != def.ID {
		t.Errorf("dedup.llm-review ConcurrencyKey = %q, want %q so two reviews cannot write the same candidates at once", def.ConcurrencyKey, def.ID)
	}
}

// TestDedupScoreSink_DistinctLaddersQueueDistinctRebands guards the dispatcher
// dedupe hazard. Registry.EnqueueOp collapses an enqueue onto an already-active
// op with the same ConcurrencyKey and BYTE-EQUAL params. Before the
// LadderFingerprint field every config PUT enqueued the identical params blob,
// so a second PUT arriving while the first re-band was still running got the
// RUNNING op's id and queued nothing — and that op had already read its ladder
// at start, so the new ladder never reached a single stored row while the PUT
// reported success with a real op id.
//
// Mutation check: delete the LadderFingerprint assignment in dedupScoreSink and
// the two marshalled params blobs become byte-identical and this fails.
func TestDedupScoreSink_DistinctLaddersQueueDistinctRebands(t *testing.T) {
	pebble := newPebbleForISBNIndexTest(t)
	es := database.NewEmbeddingStore(pebble.DB())
	p := newCalibratePlugin(t, pebble, es)
	reg := &fakeOpRegistry{enqueueID: "01JRESCOREOP"}
	p.SetRescoreStarter(reg.startRescore)

	first := unified.DefaultScoreConfig()
	first.BandCertainMin = 93
	second := unified.DefaultScoreConfig()
	second.BandCertainMin = 95

	if _, err := p.dedupScoreSink(context.Background(), first); err != nil {
		t.Fatalf("first sink call: %v", err)
	}
	if _, err := p.dedupScoreSink(context.Background(), second); err != nil {
		t.Fatalf("second sink call: %v", err)
	}
	if len(reg.params) != 2 {
		t.Fatalf("expected two enqueues, got %d", len(reg.params))
	}
	a, err := json.Marshal(reg.params[0])
	if err != nil {
		t.Fatalf("marshal first params: %v", err)
	}
	b, err := json.Marshal(reg.params[1])
	if err != nil {
		t.Fatalf("marshal second params: %v", err)
	}
	if bytes.Equal(a, b) {
		t.Fatalf("two different ladders produced byte-equal op params (%s); the dispatcher would collapse the second re-band onto the first and the new ladder would never reach the stored rows", a)
	}
}

// TestDedupScoreSink_SameLadderDedupesOnPurpose is the other half: the
// fingerprint must not simply defeat the dedupe. Re-enqueueing the SAME ladder
// has to stay byte-identical so the dispatcher collapses it — an active re-band
// for exactly this ladder already does the work a second pass would repeat.
func TestDedupScoreSink_SameLadderDedupesOnPurpose(t *testing.T) {
	pebble := newPebbleForISBNIndexTest(t)
	es := database.NewEmbeddingStore(pebble.DB())
	p := newCalibratePlugin(t, pebble, es)
	reg := &fakeOpRegistry{enqueueID: "01JRESCOREOP"}
	p.SetRescoreStarter(reg.startRescore)

	cfg := unified.DefaultScoreConfig()
	cfg.BandCertainMin = 93

	for i := range 2 {
		if _, err := p.dedupScoreSink(context.Background(), cfg); err != nil {
			t.Fatalf("sink call %d: %v", i, err)
		}
	}
	a, _ := json.Marshal(reg.params[0])
	b, _ := json.Marshal(reg.params[1])
	if !bytes.Equal(a, b) {
		t.Errorf("the same ladder produced different op params (%s vs %s); the dispatcher would queue a redundant second full-backlog re-band", a, b)
	}
}
