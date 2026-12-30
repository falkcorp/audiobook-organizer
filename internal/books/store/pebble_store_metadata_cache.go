// file: internal/books/store/pebble_store_metadata_cache.go
// guid: 3f8b41d7-9e26-4c05-b1a8-7d0e5c26f934

package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"strings"
	"sync"

	"github.com/cockroachdb/pebble/v2"

	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// metadataCacheKeyPrefix is the prefix every per-book cache key shares.
const metadataCacheKeyPrefix = "metadata_cache:"

func metadataCacheKey(bookID string) []byte {
	return []byte(metadataCacheKeyPrefix + bookID)
}

// metadataCacheLog is the process log of the metadata_cache keyspace.
var metadataCacheLog = logger.New("database.metadata-cache")

// metadataCacheLock is bookID's stripe of PebbleStore.metadataCacheLocks. It
// is also the book's identification lock (ident_state.go): every write of an
// identification input holds it from the read of the old state row through
// the commit.
func (p *PebbleStore) metadataCacheLock(bookID string) *sync.Mutex {
	return &p.metadataCacheLocks[p.metadataCacheStripe(bookID)]
}

// metadataCacheStripe is the index of bookID's stripe.
func (p *PebbleStore) metadataCacheStripe(bookID string) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(bookID))
	return int(h.Sum32() % uint32(len(p.metadataCacheLocks)))
}

// GetMetadataCache reads the cache entry for bookID, or returns
// (nil, nil) when the key is absent.
func (p *PebbleStore) GetMetadataCache(bookID string) (*MetadataCandidateCache, error) {
	val, closer, err := p.db.Get(metadataCacheKey(bookID))
	if err != nil {
		if errors.Is(err, pebble.ErrNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("pebble get metadata_cache:%s: %w", bookID, err)
	}
	defer closer.Close()

	var entry MetadataCandidateCache
	if err := json.Unmarshal(val, &entry); err != nil {
		return nil, fmt.Errorf("decode metadata_cache:%s: %w", bookID, err)
	}
	return &entry, nil
}

// PutMetadataCache writes (or replaces) the cache entry for entry.BookID.
//
// The row and the book's identification state (ident_state.go) are written
// in ONE batch, under the book's cache stripe, so the state can never
// describe a row that was not written (or miss one that was).
func (p *PebbleStore) PutMetadataCache(entry *MetadataCandidateCache) error {
	if entry == nil || entry.BookID == "" {
		return fmt.Errorf("PutMetadataCache: nil entry or empty BookID")
	}
	data, err := json.Marshal(entry)
	if err != nil {
		return fmt.Errorf("encode metadata_cache:%s: %w", entry.BookID, err)
	}
	mu := p.metadataCacheLock(entry.BookID)
	mu.Lock()
	defer mu.Unlock()
	if err := p.commitMetadataCacheWrite(entry.BookID, data, entry); err != nil {
		return fmt.Errorf("pebble set metadata_cache:%s: %w", entry.BookID, err)
	}
	p.bumpMetadataCacheGeneration(entry.BookID)
	return nil
}

// DeleteMetadataCache removes the cache entry for bookID. Missing
// keys are not an error. The removal and the book's identification state
// commit in one batch, as in PutMetadataCache.
func (p *PebbleStore) DeleteMetadataCache(bookID string) error {
	mu := p.metadataCacheLock(bookID)
	mu.Lock()
	defer mu.Unlock()
	if err := p.commitMetadataCacheWrite(bookID, nil, nil); err != nil {
		return fmt.Errorf("pebble delete metadata_cache:%s: %w", bookID, err)
	}
	p.bumpMetadataCacheGeneration(bookID)
	return nil
}

// commitMetadataCacheWrite sets (data non-nil) or deletes bookID's cache row
// and stages the book's identification state derived from entry (nil: no
// row) and the book as stored, in one synced batch. The caller holds the
// book's cache stripe. A book write that changes an identification input
// holds the same stripe through its commit, so the book read here is the
// committed one.
func (p *PebbleStore) commitMetadataCacheWrite(bookID string, data []byte, entry *MetadataCandidateCache) error {
	batch := p.db.NewBatch()
	defer batch.Close()
	var err error
	if data != nil {
		err = batch.Set(metadataCacheKey(bookID), data, nil)
	} else {
		err = batch.Delete(metadataCacheKey(bookID), nil)
	}
	if err != nil {
		return err
	}
	t := p.beginIdent(batch)
	defer t.end(false)
	// The raw book row, partially decoded (readIdentBook), read inside the
	// transaction so a Reset cannot land between it and the commit: a book
	// row that will not decode is staged as no book, and the cache write
	// still succeeds, as it did before the index existed.
	book, _, err := p.readIdentBook(bookID)
	if err != nil {
		return err
	}
	if err := t.stage(bookID, book, identCacheViewOf(entry)); err != nil {
		return err
	}
	return p.commitIdentBatch(batch, t, pebble.Sync)
}

// ListMetadataCacheKeys lives in pebble_store_metadata_cache_summaries.go: it
// is served from an in-process index kept current by the change log below.

// MetadataCacheGeneration is the metadata-cache generation: the number of
// writes to the "metadata_cache:" keyspace since this store was opened. Every
// writer moves it, after its commit, and records the book it wrote
// (MetadataCacheChangedSince):
//
//   - PutMetadataCache and DeleteMetadataCache;
//   - UpdateBook, when a retitle or re-credit marks the book's cache row
//     Stale in the book's own batch, or an ASIN replacement stamps it;
//   - DeleteBook, which deletes the row with the book's other sidecars;
//   - SetRaw, DeleteRaw, DeleteRawBatch and ApplyRawBatch on a key under the
//     prefix;
//   - Reset, which wipes everything (and so records no book: a reader behind
//     it is told to rebuild).
//
// Each of them also keeps the book identification index (ident_state.go)
// current in the same batch, under the book's cache stripe: Put and Delete
// through commitMetadataCacheWrite, UpdateBook/CreateBook/DeleteBook through
// their identTxn, the raw writers through stageIdentForRawCacheWrites, and
// Reset by stamping an empty built index.
//
// A reader holding something derived from the cache -- the review listing's
// snapshot -- compares it to the value it read when it began building, to
// learn for the cost of an atomic load whether anything it read can have
// changed, and asks MetadataCacheChangedSince which rows. It is per process
// and starts at 0 on every open: a value is only comparable with another from
// the same store.
func (p *PebbleStore) MetadataCacheGeneration() uint64 {
	return p.cacheGen.Value()
}

// asinReplacedOnWrite reports whether a book write takes oldBook's non-empty
// ASIN away: replaced by another value or cleared. Filling an empty ASIN, or
// rewriting it with a different case or spacing, is not.
func asinReplacedOnWrite(oldBook, newBook *Book) (old string, replaced bool) {
	if oldBook == nil || oldBook.ASIN == nil {
		return "", false
	}
	old = strings.TrimSpace(*oldBook.ASIN)
	if old == "" {
		return "", false
	}
	cur := ""
	if newBook != nil && newBook.ASIN != nil {
		cur = strings.TrimSpace(*newBook.ASIN)
	}
	return old, !strings.EqualFold(old, cur)
}

// stageCacheASINStamp records, in the book write's batch, that the book's
// cached candidates were fetched for oldASIN (FetchedForASIN), when the row
// exists and has no value yet. A row that already records one keeps it:
// that is still the ASIN its candidates were fetched for, so an ASIN
// replaced and later restored reads as current again.
//
// The caller must hold the book's metadataCacheLock until the batch commits;
// staged reports whether the row was rewritten (the caller then bumps the
// cache generation after the commit).
func (p *PebbleStore) stageCacheASINStamp(batch *GatedBatch, bookID, oldASIN string) (staged bool, after *MetadataCandidateCache, err error) {
	return p.stageCacheRowStamp(batch, bookID, false, oldASIN)
}

// stageCacheStaleStamp records, in the book write's batch, that the book was
// retitled or re-credited after its cached candidates were fetched: the row
// is kept, marked Stale, with StaleQuestionFP set to the SearchFingerprint of
// the question the candidates answer. Every apply gate then refuses the row
// (metafetch.CandidateIdentityStale) and the candidate fetch picks the book
// for refetch. Before this the write deleted the row, which lost 1,180
// candidate rows on 2026-10-06.
//
// A row that is already Stale keeps its OLDEST fingerprint: that is the
// question the candidates were really fetched for. An absent row writes
// nothing (no tombstone). When the same write also replaced the book's ASIN,
// oldASIN is that ASIN and is stamped (FetchedForASIN, if empty) in the same
// rewrite; pass "" when it was not replaced. A row that cannot be read is
// dropped, as stageCacheASINStamp does.
//
// The caller must hold the book's metadataCacheLock until the batch commits;
// staged reports whether the row was rewritten or dropped (the caller then
// bumps the cache generation after the commit).
func (p *PebbleStore) stageCacheStaleStamp(batch *GatedBatch, bookID, oldASIN string) (staged bool, after *MetadataCandidateCache, err error) {
	return p.stageCacheRowStamp(batch, bookID, true, oldASIN)
}

// stageCacheRowStamp is the one read-modify-write both stamps share, so a
// write that is a retitle and an ASIN replacement rewrites the row once.
// after is the row as the batch leaves it (nil: no row), which the book
// write derives the identification state from.
func (p *PebbleStore) stageCacheRowStamp(batch *GatedBatch, bookID string, markStale bool, oldASIN string) (staged bool, after *MetadataCandidateCache, err error) {
	entry, err := p.GetMetadataCache(bookID)
	if err != nil {
		// A row that cannot be read cannot be stamped. Keeping it unstamped
		// would let candidates fetched for the old identity read as current,
		// so it is dropped instead: the next fetch rewrites it.
		metadataCacheLog.Warn("metadata_cache:%s unreadable while its book's identity changed; dropping it: %v",
			logger.SanitizeLogValue(bookID), err)
		staged, err := p.stageDeleteIfPresent(batch, metadataCacheKey(bookID))
		return staged, nil, err
	}
	if entry == nil {
		return false, nil, nil
	}
	changed := false
	if markStale && !entry.Stale {
		entry.Stale = true
		entry.StaleQuestionFP = entry.SearchFingerprint
		// The answers of "nothing" so far were to the question the row is now
		// stale against. Dropped, so any a Stale row holds came from a search
		// made after this mark (metafetch.StaleRowAnswer relies on it).
		entry.EmptyAnswers = nil
		changed = true
	}
	if oldASIN != "" && strings.TrimSpace(entry.FetchedForASIN) == "" {
		entry.FetchedForASIN = oldASIN
		changed = true
	}
	if !changed {
		return false, entry, nil
	}
	data, err := json.Marshal(entry)
	if err != nil {
		return false, nil, fmt.Errorf("encode metadata_cache:%s: %w", bookID, err)
	}
	if err := batch.Set(metadataCacheKey(bookID), data, nil); err != nil {
		return false, nil, err
	}
	return true, entry, nil
}
