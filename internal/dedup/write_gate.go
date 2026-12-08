// file: internal/dedup/write_gate.go
// version: 1.0.0
// guid: b95c5212-7fdc-4b20-8759-97c7fdb760de
// last-edited: 2026-12-06

package dedup

import "context"

// The engine's write gate (F5-18, TODO-F5-18-GATED-ENGINE; seams.d/F5-04.md,
// "Engine writes are the engine's").
//
// The engine writes candidates, labels, embeddings, tags, checkpoints, the
// merge journal and merges through its own stores. Under the native task
// kernel every one of those writes must go through the run's gated
// tasks.Writer, so the run's fence, its Preview refusal and its declared
// Effects apply to each store call, not to the engine method as a whole: a
// FullScan runs for hours, and one admission at its start would let it keep
// writing after the run was fenced.
//
// The gate rides on the context, not on the engine. The engine is a process
// singleton: its score config is replaced at runtime, its window-collector
// counters and ANN mirror are shared, and two runs (an embed-scan and a
// full-scan) can call it at the same time, each with its own writer. A gate
// field would make every run share one writer; a per-run copy of the engine
// would fork its live state. A context value is per call and per run.
//
// With no gate on the context (HEAD's operations, the HTTP handlers, the
// aijobs verdict callback, the import subscriber) every write runs exactly as
// before: gatedWrite calls fn directly.
//
// Each write site names one of the WriteMethods below. The books module maps
// each to the resources the call can write (internal/plugins/dedup,
// engineGateRows) and refuses a method with no row, so a write site added here
// without a row fails closed in a native run, and
// TestEngineGateRows_CoverEveryWriteMethod fails at build time.

// WriteGate admits one engine store write. Write calls fn at most once, and
// only when the run may write method's resources; otherwise it returns the
// refusal (tasks.ErrFenced, tasks.ErrPreview or tasks.ErrOutsideEffects,
// wrapped) without calling fn.
type WriteGate interface {
	Write(ctx context.Context, method string, subject WriteSubject, fn func() error) error
}

// WriteSubject is the entity one write is about: Kind is the resource family
// of the row ("embeddings", "books", "operations"), ID the row's id, empty for
// a bulk write.
type WriteSubject struct {
	Kind string
	ID   string
}

// The engine's gated write methods. Each is one store call.
const (
	// Candidate, label and embedding rows (the embedding store's keyspace).
	WriteCanonicalizeCandidates = "Engine.CanonicalizeCandidates"
	WriteDeleteCandidate        = "Engine.DeleteCandidate"
	WriteUpsertCandidate        = "Engine.UpsertCandidate"
	WriteUpsertLabeledExample   = "Engine.UpsertLabeledExample"
	WriteUpdateCandidateStatus  = "Engine.UpdateCandidateStatus"
	WriteReclassifyCandidate    = "Engine.ReclassifyCandidate"
	WriteMarkCandidatesMerged   = "Engine.MarkCandidatesAsMergedForEntity"
	WriteUpdateCandidateScores  = "Engine.UpdateCandidateScores"
	WriteSyncCandidateWrites    = "Engine.SyncCandidateWrites"
	WriteUpsertEmbedding        = "Engine.UpsertEmbedding"
	WriteDeleteEmbedding        = "Engine.DeleteEmbedding"
	WriteUpsertANN              = "Engine.UpsertANN"
	WriteDeleteANN              = "Engine.DeleteANN"
	WritePutMergeJournal        = "Engine.PutAutoMergeJournalEntry"
	WriteCreateMergeJournal     = "Engine.PutAutoMergeJournalEntryIfAbsent"
	WriteCloseMergeJournal      = "Engine.CloseAutoMergeJournalEntry"
	WriteSubmitReviewJob        = "Engine.SubmitDedupReviewJob"
	WriteEnsureSingletonBookTag = "Engine.EnsureSingletonBookTag"
	WriteSaveCheckpoint         = "Engine.SaveCheckpoint"
	WriteClearCheckpoint        = "Engine.ClearCheckpoint"
	WriteMergeBooks             = "Engine.MergeBooks"
)

// WriteMethods is every gated write method, for the row table's coverage test.
func WriteMethods() []string {
	return []string{
		WriteCanonicalizeCandidates, WriteDeleteCandidate, WriteUpsertCandidate,
		WriteUpsertLabeledExample, WriteUpdateCandidateStatus, WriteReclassifyCandidate,
		WriteMarkCandidatesMerged, WriteUpdateCandidateScores, WriteSyncCandidateWrites,
		WriteUpsertEmbedding, WriteDeleteEmbedding, WriteUpsertANN, WriteDeleteANN,
		WritePutMergeJournal, WriteCreateMergeJournal, WriteCloseMergeJournal,
		WriteSubmitReviewJob, WriteEnsureSingletonBookTag, WriteSaveCheckpoint,
		WriteClearCheckpoint, WriteMergeBooks,
	}
}

type writeGateKey struct{}

// WithWriteGate returns ctx carrying g: every engine write made under the
// returned context goes through g. A nil g returns ctx unchanged.
func WithWriteGate(ctx context.Context, g WriteGate) context.Context {
	if g == nil {
		return ctx
	}
	return context.WithValue(ctx, writeGateKey{}, g)
}

// writeGateFrom is the gate ctx carries, or nil.
func writeGateFrom(ctx context.Context) WriteGate {
	if ctx == nil {
		return nil
	}
	g, _ := ctx.Value(writeGateKey{}).(WriteGate)
	return g
}

// gatedWrite performs one engine store write through ctx's gate, or directly
// when ctx carries none.
func gatedWrite(ctx context.Context, method string, subject WriteSubject, fn func() error) error {
	g := writeGateFrom(ctx)
	if g == nil {
		return fn()
	}
	return g.Write(ctx, method, subject, fn)
}

// gatedValue is gatedWrite for a call that returns a value. On a refusal the
// zero value is returned with the refusal.
func gatedValue[T any](ctx context.Context, method string, subject WriteSubject, fn func() (T, error)) (T, error) {
	var out T
	err := gatedWrite(ctx, method, subject, func() error {
		v, err := fn()
		out = v
		return err
	})
	return out, err
}

// Subject helpers: the resource family names match pkg/ops (ResEmbeddings,
// ResBooks, ResOperations) so the books gate can build its refs from them.
func embSubject(id string) WriteSubject  { return WriteSubject{Kind: "embeddings", ID: id} }
func bookSubject(id string) WriteSubject { return WriteSubject{Kind: "books", ID: id} }
func opSubject(id string) WriteSubject   { return WriteSubject{Kind: "operations", ID: id} }
