// file: internal/plugins/dedup/emb_reencode_head_test.go
// version: 1.0.0
// guid: ecc1993c-a85a-453e-8a11-e6a7a0f8c934
// last-edited: 2026-12-07

// Package dedup — op dedup.emb-reencode (T021, SPEC 3 §3).
//
// Why this op exists: before T021 all emb:v: blobs were raw float32
// (4 bytes per dimension, no version header — "v0" format).  T021 introduces
// float16+zstd encoding ("v1"), which halves the stored size per vector and
// applies a ~2–3× zstd compression ratio on top, yielding ~3.5–4× total
// reduction (~450 MB disk saved at 50K books × 3072 dims).
//
// This op iterates every emb:v: key, re-writes v0 blobs as v1, and leaves v1
// blobs untouched (idempotent).  A versioned flag `emb_f16_v1_done` is written
// on completion so re-triggering is safe.  The op defaults to dry-run (reports
// counts and the expected compression ratio without writing) — pass
// `{"apply":true}` to commit the re-encoding.
//
// Resumability: a batch-commit pattern writes up to batchSize rows at once, so
// a crash mid-run loses at most batchSize rewrites.  On restart the op re-scans
// from the beginning; v1 rows are skipped in O(1) (first-byte check), so the
// work is proportional to remaining v0 rows only.
//
// Rollback: dual-read is retained forever (decodeVector handles both v0 and v1).
// To revert writes, revert the encodeVector change so new writes are v0 again;
// existing v1 rows remain readable.

package dedup

import (
	"fmt"

	"github.com/cockroachdb/pebble/v2"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// embReencodeParams are the JSON parameters accepted by the op.
type embReencodeParams struct {
	// Apply, if true, writes re-encoded v1 blobs.  Default false (dry-run):
	// the op reports counts and the expected compression ratio only.
	Apply bool `json:"apply"`
}

// headReencodeStore is HEAD's reads for the core: the embedding store's raw rows
// and the done-flag setting from the main store.
type headReencodeStore struct {
	emb      *database.EmbeddingStore
	settings interface {
		GetSetting(key string) (*database.Setting, error)
	}
}

func (h headReencodeStore) GetSetting(key string) (*database.Setting, error) {
	return h.settings.GetSetting(key)
}

func (h headReencodeStore) ScanEmbeddingRows(fn func(key, value []byte) error) error {
	db := h.emb.PebbleDB()
	if db == nil {
		return fmt.Errorf("embedding store PebbleDB handle is nil")
	}
	const embVecPfx = "emb:v:" // mirrors the const in embedding_store.go
	prefix := []byte(embVecPfx)
	upper := pebbleUpperBound(prefix)

	iter, err := db.NewIter(&pebble.IterOptions{LowerBound: prefix, UpperBound: upper})
	if err != nil {
		return fmt.Errorf("emb-reencode: open iterator: %w", err)
	}
	for iter.First(); iter.Valid(); iter.Next() {
		if err := fn(iter.Key(), iter.Value()); err != nil {
			iter.Close()
			return err
		}
	}
	if err := iter.Error(); err != nil {
		iter.Close()
		return fmt.Errorf("emb-reencode: scan error: %w", err)
	}
	iter.Close()
	return nil
}

// headReencodeWriter is HEAD's writes for the core: each method calls exactly
// what the HEAD body called.
type headReencodeWriter struct {
	emb      *database.EmbeddingStore
	settings interface {
		SetSetting(key, value, typ string, isSecret bool) error
	}
}

func (h headReencodeWriter) ReencodeRows(chunk []reencodeTarget) error {
	db := h.emb.PebbleDB()
	if db == nil {
		return fmt.Errorf("embedding store PebbleDB handle is nil")
	}
	return reencodeChunkOn(db, chunk)
}

func (h headReencodeWriter) SetSetting(key, value, typ string, isSecret bool) error {
	return h.settings.SetSetting(key, value, typ, isSecret)
}
