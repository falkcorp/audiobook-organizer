// file: internal/plugins/dedup/gated_engine.go
// version: 1.0.1
// guid: 9e41c7b3-5a28-4d06-8f1e-6b2d3c90a7e5
// last-edited: 2026-12-07

package dedup

import (
	"context"
	"fmt"
	"slices"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/books/writer"
	dedupengine "github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
)

// The gated dedup engine (F5-18, TODO-F5-18-GATED-ENGINE): the live engine with
// each of its store writes made through the run's gated tasks.Writer
// (seams.d/F5-04.md, "Engine writes are the engine's").
//
// It is not a second engine. The live *dedup.Engine is a process singleton with
// live score config, a shared ANN mirror and window-collector counters, and two
// runs may call it at once; each GatedEngine call hands the live engine a
// context carrying this run's gate (dedup.WithWriteGate), and the engine routes
// every store write through the gate it finds there (internal/dedup
// write_gate.go). So the fence, the Preview refusal and the Effects check apply
// to each write as it is made: a FullScan fenced an hour in stops writing at its
// next store call, not at its end.
//
// What the gate does not cover, by design: the engine's background work
// (ANN hydrate and reconcile, the import subscriber's CheckBook), the HTTP
// handlers' merges and unmerges, and the aijobs verdict callback
// (Engine.ApplyVerdicts), none of which runs inside a task run.

// GateableEngine is the live engine's calls a GatedEngine forwards: every
// WriteEngine method and AcoustID's scan. *dedup.Engine satisfies it.
type GateableEngine interface {
	GateableScans
	GateableEmbeds
}

// GateableScans is the engine's scan, rescore, resolve and drain calls.
type GateableScans interface {
	PurgeStaleCandidates(ctx context.Context) (int, error)
	AutoResolveCertain(ctx context.Context, apply bool, maxMerges, sampleCap int, budget dedupengine.AutoResolveCap) (dedupengine.AutoResolveResult, error)
	FullScan(ctx context.Context, progress func(phase string, done, total int)) error
	Rescore(ctx context.Context, apply bool) (dedupengine.RescoreResult, error)
	BookSignatureScan(ctx context.Context, progress func(done, total int)) error
	DrainStaleCandidates(ctx context.Context, opID string, apply bool, progress dedupengine.DrainStaleProgressFunc) (*dedupengine.DrainStaleResult, error)
	CheckBook(ctx context.Context, bookID string) (bool, error)
	AcoustIDScan(ctx context.Context, progress func(done, total int)) error
}

// GateableEmbeds is the engine's embedding and LLM review calls.
type GateableEmbeds interface {
	EmbedBook(ctx context.Context, bookID string) (dedupengine.EmbedStatus, error)
	EmbedBooksAsync(ctx context.Context) (batchID string, count int, err error)
	EmbedConcurrency(fallback int) int
	EmbedReadiness() error
	EmbedBooks(ctx context.Context, bookIDs []string) (map[string]dedupengine.EmbedStatus, error)
	ScorePairsForBook(ctx context.Context, aID string, inputs []dedupengine.RescorePairInput) ([]dedupengine.RescorePairResult, error)
	LLMReviewConfigured() bool
	RunLLMReviewWithHooks(ctx context.Context, hooks dedupengine.LLMReviewHooks) error
}

var _ GateableEngine = (*dedupengine.Engine)(nil)

// engineGateRows maps each of the engine's gated write methods
// (dedup.WriteMethods) to every resource the store call can write, by THE RULE
// of resources.Table:
//
//   - candidate, label and emb:v: rows, the auto-merge journal and the persistent
//     ANN mirror of the emb:v: rows all live in the embedding keyspace:
//     embeddings (seams.d/F5-04.md); so does the LLM review job submit, the
//     stand-in F5-04 records for the ai_jobs row (no ResAIJobs exists);
//   - a singleton book tag is the book_tag: row, books (MetafetchApplyRows'
//     AddBookTagWithSource and RemoveBookTagsByPrefix rows);
//   - the drain checkpoint is an opstate: row, operations (shared
//     SaveOperationState and DeleteOperationState rows);
//   - the merge is the shared MergeBooks row.
func engineGateRows() (writer.Rows, error) {
	shared := writer.SharedRows()
	mergeRow, ok := shared["MergeBooks"]
	if !ok {
		return nil, fmt.Errorf("dedup: no resource row for MergeBooks")
	}
	one := func(r ops.Resource) []ops.Resource { return []ops.Resource{r} }
	rows := writer.Rows{}
	for _, m := range []string{
		dedupengine.WriteCanonicalizeCandidates, dedupengine.WriteDeleteCandidate,
		dedupengine.WriteUpsertCandidate, dedupengine.WriteUpsertLabeledExample,
		dedupengine.WriteUpdateCandidateStatus, dedupengine.WriteReclassifyCandidate,
		dedupengine.WriteMarkCandidatesMerged, dedupengine.WriteUpdateCandidateScores,
		dedupengine.WriteSyncCandidateWrites, dedupengine.WriteUpsertEmbedding,
		dedupengine.WriteDeleteEmbedding, dedupengine.WriteUpsertANN, dedupengine.WriteDeleteANN,
		dedupengine.WritePutMergeJournal, dedupengine.WriteCreateMergeJournal,
		dedupengine.WriteCloseMergeJournal, dedupengine.WriteSubmitReviewJob,
	} {
		rows[m] = one(ops.ResEmbeddings)
	}
	rows[dedupengine.WriteEnsureSingletonBookTag] = one(ops.ResBooks)
	rows[dedupengine.WriteSaveCheckpoint] = one(ops.ResOperations)
	rows[dedupengine.WriteClearCheckpoint] = one(ops.ResOperations)
	rows[dedupengine.WriteMergeBooks] = slices.Clone(mergeRow)
	return rows, nil
}

// engineWriteGate is dedup.WriteGate over a run's books Gate: one engine store
// call is one gated write stamped with its method's whole row.
type engineWriteGate struct{ g *writer.Gate }

func (e engineWriteGate) Write(ctx context.Context, method string, subject dedupengine.WriteSubject, fn func() error) error {
	return e.g.Err(ctx, method, writer.Ref(subject.Kind, subject.ID), fn)
}

// GatedEngine is the live engine behind one run's write gate. It satisfies
// WriteEngine and AcoustID's ScanEngine.
type GatedEngine struct {
	live GateableEngine
	gate dedupengine.WriteGate
}

var _ WriteEngine = (*GatedEngine)(nil)

// NewGatedEngine returns the factory the books module hands in as
// BooksTaskInputs.NewEngine and as AcoustID's NewEngine: for each run, the
// live engine behind that run's writer. A nil writer (a Preview or ReadOnly
// run) gives an engine whose every write is refused. A nil live engine is an
// error: the caller has no engine and must not register the engine kinds.
func NewGatedEngine(live GateableEngine) (func(tasks.Writer) *GatedEngine, error) {
	if !isSet(live) {
		return nil, fmt.Errorf("dedup: NewGatedEngine: no live engine")
	}
	rows, err := engineGateRows()
	if err != nil {
		return nil, err
	}
	return func(w tasks.Writer) *GatedEngine {
		return &GatedEngine{live: live, gate: engineWriteGate{g: newBooksGate(w, rows)}}
	}, nil
}

func (g *GatedEngine) ctx(ctx context.Context) context.Context {
	return dedupengine.WithWriteGate(ctx, g.gate)
}

func (g *GatedEngine) PurgeStaleCandidates(ctx context.Context) (int, error) {
	return g.live.PurgeStaleCandidates(g.ctx(ctx))
}

func (g *GatedEngine) AutoResolveCertain(ctx context.Context, apply bool, maxMerges, sampleCap int, budget dedupengine.AutoResolveCap) (dedupengine.AutoResolveResult, error) {
	return g.live.AutoResolveCertain(g.ctx(ctx), apply, maxMerges, sampleCap, budget)
}

func (g *GatedEngine) FullScan(ctx context.Context, progress func(phase string, done, total int)) error {
	return g.live.FullScan(g.ctx(ctx), progress)
}

func (g *GatedEngine) Rescore(ctx context.Context, apply bool) (dedupengine.RescoreResult, error) {
	return g.live.Rescore(g.ctx(ctx), apply)
}

func (g *GatedEngine) BookSignatureScan(ctx context.Context, progress func(done, total int)) error {
	return g.live.BookSignatureScan(g.ctx(ctx), progress)
}

func (g *GatedEngine) DrainStaleCandidates(ctx context.Context, opID string, apply bool, progress dedupengine.DrainStaleProgressFunc) (*dedupengine.DrainStaleResult, error) {
	return g.live.DrainStaleCandidates(g.ctx(ctx), opID, apply, progress)
}

func (g *GatedEngine) CheckBook(ctx context.Context, bookID string) (bool, error) {
	return g.live.CheckBook(g.ctx(ctx), bookID)
}

func (g *GatedEngine) EmbedBook(ctx context.Context, bookID string) (dedupengine.EmbedStatus, error) {
	return g.live.EmbedBook(g.ctx(ctx), bookID)
}

func (g *GatedEngine) EmbedBooksAsync(ctx context.Context) (string, int, error) {
	return g.live.EmbedBooksAsync(g.ctx(ctx))
}

func (g *GatedEngine) EmbedConcurrency(fallback int) int { return g.live.EmbedConcurrency(fallback) }

func (g *GatedEngine) EmbedReadiness() error { return g.live.EmbedReadiness() }

func (g *GatedEngine) EmbedBooks(ctx context.Context, bookIDs []string) (map[string]dedupengine.EmbedStatus, error) {
	return g.live.EmbedBooks(g.ctx(ctx), bookIDs)
}

func (g *GatedEngine) ScorePairsForBook(ctx context.Context, aID string, inputs []dedupengine.RescorePairInput) ([]dedupengine.RescorePairResult, error) {
	return g.live.ScorePairsForBook(g.ctx(ctx), aID, inputs)
}

func (g *GatedEngine) LLMReviewConfigured() bool { return g.live.LLMReviewConfigured() }

func (g *GatedEngine) RunLLMReviewWithHooks(ctx context.Context, hooks dedupengine.LLMReviewHooks) error {
	return g.live.RunLLMReviewWithHooks(g.ctx(ctx), hooks)
}

// AcoustIDScan is acoustid.scan's engine call (acoustid.ScanEngine).
func (g *GatedEngine) AcoustIDScan(ctx context.Context, progress func(done, total int)) error {
	return g.live.AcoustIDScan(g.ctx(ctx), progress)
}
