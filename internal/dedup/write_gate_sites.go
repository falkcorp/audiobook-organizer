// file: internal/dedup/write_gate_sites.go
// guid: 4c7e2a19-8d35-4f60-b1a7-3e9d05c6f284

package dedup

import (
	"context"
	"strconv"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/operations"
)

// The engine's store writes, one helper per store call, each through
// gatedWrite (write_gate.go). A write site in the engine calls one of these and
// never the store method directly, so the gate sees every write a native run
// makes. Each helper does exactly what the direct call did when ctx carries no
// gate.

func candSubject(id int64) WriteSubject { return embSubject(strconv.FormatInt(id, 10)) }

func (de *Engine) canonicalizeCandidates(ctx context.Context) (rewritten, deleted int, err error) {
	err = gatedWrite(ctx, WriteCanonicalizeCandidates, embSubject(""), func() error {
		var e error
		rewritten, deleted, e = de.embedStore.CanonicalizeCandidates()
		return e
	})
	return rewritten, deleted, err
}

func (de *Engine) deleteCandidate(ctx context.Context, id int64) error {
	return gatedWrite(ctx, WriteDeleteCandidate, candSubject(id), func() error {
		return de.embedStore.DeleteCandidate(id)
	})
}

func (de *Engine) upsertCandidateRow(ctx context.Context, c database.DedupCandidate) (id int64, isNew bool, err error) {
	err = gatedWrite(ctx, WriteUpsertCandidate, embSubject(c.EntityType+":"+c.EntityAID+":"+c.EntityBID), func() error {
		var e error
		id, isNew, e = de.embedStore.UpsertCandidateNew(c)
		return e
	})
	return id, isNew, err
}

func (de *Engine) upsertLabeledExample(ctx context.Context, ex database.LabeledExample) error {
	return gatedWrite(ctx, WriteUpsertLabeledExample, candSubject(ex.CandidateID), func() error {
		return de.embedStore.UpsertLabeledExample(ex)
	})
}

func (de *Engine) updateCandidateStatus(ctx context.Context, id int64, status string) error {
	return gatedWrite(ctx, WriteUpdateCandidateStatus, candSubject(id), func() error {
		return de.embedStore.UpdateCandidateStatus(id, status)
	})
}

func (de *Engine) reclassifyCandidate(ctx context.Context, id int64, from, to string) error {
	return gatedWrite(ctx, WriteReclassifyCandidate, candSubject(id), func() error {
		return de.embedStore.ReclassifyCandidate(id, from, to)
	})
}

func (de *Engine) markCandidatesMerged(ctx context.Context, entityType, entityID string) (int, error) {
	return gatedValue(ctx, WriteMarkCandidatesMerged, embSubject(entityType+":"+entityID), func() (int, error) {
		return de.embedStore.MarkCandidatesAsMergedForEntity(entityType, entityID)
	})
}

func (de *Engine) updateCandidateScores(ctx context.Context, updates []database.CandidateScoreUpdate) (applied int, failed []int64, err error) {
	err = gatedWrite(ctx, WriteUpdateCandidateScores, embSubject(""), func() error {
		var e error
		applied, failed, e = de.rescoreStore().UpdateCandidateScores(updates)
		return e
	})
	return applied, failed, err
}

func (de *Engine) syncCandidateWrites(ctx context.Context) error {
	return gatedWrite(ctx, WriteSyncCandidateWrites, embSubject(""), func() error {
		return de.rescoreStore().SyncCandidateWrites()
	})
}

func (de *Engine) upsertEmbedding(ctx context.Context, e database.Embedding) error {
	return gatedWrite(ctx, WriteUpsertEmbedding, embSubject(e.EntityType+":"+e.EntityID), func() error {
		return de.embedStore.Upsert(e)
	})
}

func (de *Engine) deleteEmbedding(ctx context.Context, entityType, entityID string) error {
	return gatedWrite(ctx, WriteDeleteEmbedding, embSubject(entityType+":"+entityID), func() error {
		return de.embedStore.Delete(entityType, entityID)
	})
}

// upsertANN and deleteANN write the persistent ANN mirror of the emb:v: rows
// (chromem, a derived copy of the embeddings), so they carry the embeddings row.
func (de *Engine) upsertANN(ctx context.Context, entityType, entityID string, vec []float32, meta map[string]string) error {
	return gatedWrite(ctx, WriteUpsertANN, embSubject(entityType+":"+entityID), func() error {
		return de.chromemStore.Upsert(ctx, entityType, entityID, vec, meta)
	})
}

func (de *Engine) deleteANN(ctx context.Context, entityType, entityID string) error {
	return gatedWrite(ctx, WriteDeleteANN, embSubject(entityType+":"+entityID), func() error {
		return de.chromemStore.Delete(ctx, entityType, entityID)
	})
}

// ensureSingletonBookTag sets one singleton tag on bookID, holding the book
// (holdBooks) for the tag's read-modify-write. It writes that book's tag rows
// alone, so its version group is not held; inside a unit that already holds
// the book (an auto-resolve pair) nothing new is taken.
func (de *Engine) ensureSingletonBookTag(ctx context.Context, store database.BookTagSingletonStore, bookID, prefix, fullTag, source string) error {
	ctx, release, err := holdBooks(ctx, nil, bookID)
	if err != nil {
		return err
	}
	defer release()
	return gatedWrite(ctx, WriteEnsureSingletonBookTag, bookSubject(bookID), func() error {
		return database.EnsureSingletonBookTag(store, bookID, prefix, fullTag, source)
	})
}

func (de *Engine) saveCheckpoint(ctx context.Context, opID, opType, phase string, index, total int) error {
	return gatedWrite(ctx, WriteSaveCheckpoint, opSubject(opID), func() error {
		return operations.SaveCheckpoint(ctx, de.bookStore, opID, opType, phase, index, total)
	})
}

func (de *Engine) clearCheckpoint(ctx context.Context, opID string) error {
	return gatedWrite(ctx, WriteClearCheckpoint, opSubject(opID), func() error {
		return operations.ClearState(ctx, de.bookStore, opID)
	})
}

// singletonTagger sets one singleton book tag (database.EnsureSingletonBookTag
// semantics). collectDuration takes one; nil means it tags nothing.
type singletonTagger func(bookID, prefix, fullTag, source string) error

// tagger is the engine's singletonTagger over ctx's gate.
func (de *Engine) tagger(ctx context.Context) singletonTagger {
	return func(bookID, prefix, fullTag, source string) error {
		return de.ensureSingletonBookTag(ctx, de.bookStore, bookID, prefix, fullTag, source)
	}
}
