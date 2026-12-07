// file: internal/plugins/dedup/gated_engine_test.go
// version: 1.0.1
// guid: 6a2d9f47-1e83-4b5c-a0d7-c84e3f19b250
// last-edited: 2026-12-06

package dedup

import (
	"context"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/tasks"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/writer"
	"github.com/falkcorp/audiobook-organizer/internal/books/writer/writertest"
	dedupengine "github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/dedup/unified"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
)

// Every gated write method the engine names has a row, and the table has no
// row for a method the engine does not name: a new write site without a row
// fails here, not as an ErrNoRow refusal in a production run.
func TestEngineGateRows_CoverEveryWriteMethod(t *testing.T) {
	rows, err := engineGateRows()
	require.NoError(t, err)
	methods := dedupengine.WriteMethods()
	for _, m := range methods {
		row, ok := rows[m]
		require.True(t, ok, "engine write method %s has no gate row", m)
		require.NotEmpty(t, row, "engine write method %s has an empty row (it would pass unfenced)", m)
	}
	for m := range rows {
		require.True(t, slices.Contains(methods, m), "gate row %s names no engine write method", m)
	}
}

// engineKindWrites is the engine write methods each engine-backed kind's run
// can reach, traced from the kind's engine call through internal/dedup (the
// same traces the kinds' "Writes found" comments cite). Each method's row must
// sit inside the kind's declared Effects, or the gate would refuse a write the
// engine makes on that kind's normal path.
var engineKindWrites = func() map[tasks.Kind][]string {
	purge := []string{dedupengine.WriteCanonicalizeCandidates, dedupengine.WriteDeleteCandidate}
	merge := []string{
		dedupengine.WriteCreateMergeJournal, dedupengine.WritePutMergeJournal,
		dedupengine.WriteCloseMergeJournal, dedupengine.WriteMergeBooks,
		dedupengine.WriteUpdateCandidateStatus, dedupengine.WriteEnsureSingletonBookTag,
		dedupengine.WriteMarkCandidatesMerged,
	}
	upsert := []string{dedupengine.WriteUpsertCandidate, dedupengine.WriteUpsertLabeledExample}
	embed := []string{
		dedupengine.WriteUpsertEmbedding, dedupengine.WriteDeleteEmbedding,
		dedupengine.WriteUpsertANN, dedupengine.WriteDeleteANN,
	}
	// CheckBook and FullScan: the layer-1 checks (candidate upserts, deletes,
	// duration tags, the file-hash auto-merge), the embed, the ANN query's
	// candidate upserts, and (FullScan) the purge first.
	scan := slices.Concat(purge, merge, upsert, embed)
	return map[tasks.Kind][]string{
		purgeStaleKind:        purge,
		autoResolveKind:       merge,
		fullScanKind:          scan,
		checkBookKind:         scan,
		rescoreKind:           {dedupengine.WriteUpdateCandidateScores, dedupengine.WriteSyncCandidateWrites},
		bookSignatureScanKind: upsert,
		drainStaleKind: {
			dedupengine.WriteReclassifyCandidate, dedupengine.WriteSaveCheckpoint, dedupengine.WriteClearCheckpoint,
		},
		embedScanKind:         embed,
		embedAsyncKind:        embed,
		reembedEmbeddingsKind: embed,
		breakdownBackfillKind: nil, // ScorePairsForBook reads only
		llmReviewKind:         {dedupengine.WriteSubmitReviewJob},
		"books.acoustid.scan": upsert,
	}
}()

func TestEngineKindWrites_FitEachKindsEffects(t *testing.T) {
	rows, err := engineGateRows()
	require.NoError(t, err)
	defs, err := BooksTaskLists(newBooksFix(t).in)
	require.NoError(t, err)
	// Every engine kind is traced, and nothing else is.
	for _, k := range EngineKinds() {
		_, ok := engineKindWrites[k]
		require.True(t, ok, "engine kind %s has no write trace", k)
	}
	for k, methods := range engineKindWrites {
		t.Run(string(k), func(t *testing.T) {
			var w *writertest.Writer
			if k == "books.acoustid.scan" {
				// internal/plugins/acoustid kinds_scan.go: Writes(embeddings).
				w = writertest.ForSet(k, []entity.Ref{tasks.Res(writer.Module, string(ops.ResEmbeddings))}, tasks.ModeLive)
			} else {
				w = writertest.New(byKind(t, defs, k), tasks.ModeLive)
			}
			g := newBooksGate(w, rows)
			for _, m := range methods {
				require.NoError(t, g.Err(context.Background(), m, writer.Ref("embeddings", ""), func() error { return nil }),
					"%s's engine path writes %s outside its Effects", k, m)
			}
		})
	}
}

// gatedFixture is a real engine over a Pebble store with one pending pair that
// the purge's same-directory rule deletes, and the purge-stale kind's writer.
func gatedFixture(t *testing.T, mode tasks.Mode) (*GatedEngine, *database.EmbeddingStore, int64, *writertest.Writer) {
	t.Helper()
	store := newPebbleForISBNIndexTest(t)
	emb := database.NewEmbeddingStore(store.DB())
	live, err := dedupengine.NewEngine(emb, store, nil, nil, nil, unified.DefaultScoreConfig())
	require.NoError(t, err)
	dur, primary := 3600, true
	var ids []string
	for _, p := range []string{"/lib/X/Fracture/a.m4b", "/lib/X/Fracture/b.m4b"} {
		b, err := store.CreateBook(&database.Book{Title: "Fracture", FilePath: p, Duration: &dur, IsPrimaryVersion: &primary})
		require.NoError(t, err)
		ids = append(ids, b.ID)
	}
	sim := 0.95
	cid, _, err := emb.UpsertCandidateNew(database.DedupCandidate{EntityType: "book", EntityAID: ids[0], EntityBID: ids[1], Layer: "embedding", Similarity: &sim})
	require.NoError(t, err)

	defs, err := BooksTaskLists(newBooksFix(t).in)
	require.NoError(t, err)
	w := writertest.New(byKind(t, defs, purgeStaleKind), mode)
	factory, err := NewGatedEngine(live)
	require.NoError(t, err)
	return factory(w), emb, cid, w
}

// A live run's engine writes go through the run's writer, each stamped with its
// method, and land.
func TestGatedEngine_LiveRunWritesThroughTheRunsWriter(t *testing.T) {
	eng, emb, cid, w := gatedFixture(t, tasks.ModeLive)
	n, err := eng.PurgeStaleCandidates(context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.NoError(t, w.RequireClean())
	var names []string
	for _, wr := range w.Writes() {
		names = append(names, wr.Name)
	}
	require.Contains(t, names, writer.Module+"."+dedupengine.WriteDeleteCandidate)
	require.Contains(t, names, writer.Module+"."+dedupengine.WriteCanonicalizeCandidates)
	c, err := emb.GetCandidateByID(cid)
	require.NoError(t, err)
	require.Nil(t, c, "the admitted delete did not land")
}

// In Preview (and so when fenced: both are refusals before fn) the engine
// reaches the gate but no write is made.
func TestGatedEngine_PreviewMakesNoWrite(t *testing.T) {
	eng, emb, cid, w := gatedFixture(t, tasks.ModePreview)
	n, err := eng.PurgeStaleCandidates(context.Background())
	require.NoError(t, err)
	require.Zero(t, n)
	require.NotEmpty(t, w.Writes())
	c, err := emb.GetCandidateByID(cid)
	require.NoError(t, err)
	require.NotNil(t, c, "a Preview run deleted a candidate")
}

// A nil writer (ReadOnly run) refuses every write rather than dereferencing.
func TestGatedEngine_NilWriterRefusesEveryWrite(t *testing.T) {
	rows, err := engineGateRows()
	require.NoError(t, err)
	g := engineWriteGate{g: newBooksGate(nil, rows)}
	called := false
	err = g.Write(context.Background(), dedupengine.WriteDeleteCandidate, dedupengine.WriteSubject{Kind: "embeddings", ID: "1"}, func() error {
		called = true
		return nil
	})
	require.Error(t, err)
	require.False(t, called)
}

// NewGatedEngine refuses no engine, including a typed nil.
func TestNewGatedEngine_RefusesNoEngine(t *testing.T) {
	_, err := NewGatedEngine(nil)
	require.Error(t, err)
	_, err = NewGatedEngine((*dedupengine.Engine)(nil))
	require.Error(t, err)
}
