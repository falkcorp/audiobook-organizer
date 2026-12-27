// file: internal/books/store/pebble_store_syncid.go
// guid: 5b9bd4e0-2ee2-436d-ac81-16b93de80eb3

// Package database: sync_item keyspace — durable ABS `libraryItemId` identity.
//
// libraryItemId is the key every Audiobookshelf-compatible client stores
// progress and bookmarks against. Book ULIDs churn under untagged moves
// (version-link mints a new ULID) and dedup merges (the surviving ULID
// changes), so the id exposed to clients must be a separate, never-reused
// identity that we can repoint underneath a churning ULID.
//
// See docs/specs/2026-07-29-abs-sync-api-design.md §1.7.1, §4 for the full
// design. In short: Absorb (a target client) splits compound podcast keys by
// FIXED BYTE OFFSET (substring(0,36) / substring(37)) at 4+ call sites. Our
// Book IDs are 26-char ULIDs -- too short, and would break episode splitting.
// The syncID minted here MUST be exactly 36 characters in canonical
// hyphenated UUID form (8-4-4-4-12 hex groups) or Absorb mis-truncates it
// into the wrong /api/me/progress/... path.
//
// Two keys:
//   - sync_item:<syncID>        -> JSON-encoded SyncItem record.
//   - sync_item:book:<bookID>   -> raw bytes of the syncID (reverse index,
//     same "value is the id as raw bytes" convention as book:path:<path>).
//
// This file does not wire up any live HTTP path -- nothing reads or writes
// these keys yet. It is the foundation TASK-03 (merge-follow), TASK-04
// (backfill), and TASK-05 (survival tests) build on.
package store

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/cockroachdb/pebble/v2"
)

// SyncItem is the durable identity record behind an ABS-visible
// libraryItemId. RedirectTo empty means this is a live, client-visible
// record; non-empty means this syncID was a merge loser and now redirects to
// the winner's syncID (see RecordSyncMerge). CurrentBookID is meaningless on
// a redirect record -- it is left as whatever it was at merge time; readers
// must follow RedirectTo first (see ResolveSyncItem).
type SyncItem struct {
	SyncID        string    `json:"sync_id"`
	CurrentBookID string    `json:"current_book_id,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
	MergedFrom    []string  `json:"merged_from,omitempty"`
	RedirectTo    string    `json:"redirect_to,omitempty"`
}

// SyncIdentityStore is implemented by PebbleStore. Consumers that only have a
// database.Store value obtain it via AsSyncIdentityStore's type assertion --
// this keeps store.go untouched (repo rule: nobody edits it; every new
// capability lives in its own file) and means MemStore/mocks are not required
// to implement it.
type SyncIdentityStore interface {
	MintOrGetSyncID(bookID string) (string, error)
	GetSyncIDForBook(bookID string) (string, bool, error)
	ResolveSyncItem(syncID string) (*SyncItem, error)
	RepointSyncItem(oldBookID, newBookID string) error
	RecordSyncMerge(loserBookID, winnerBookID string) error
	// ListSyncAliases returns every syncID that still resolves to syncID
	// through a merge redirect (see the method for the walk and its limits).
	ListSyncAliases(syncID string) ([]string, error)
}

// AsSyncIdentityStore returns s as a SyncIdentityStore if it implements the
// interface (true for *PebbleStore), or nil otherwise. Callers MUST nil-check
// the result exactly like internal/merge/service.go's eidStore != nil checks.
func AsSyncIdentityStore(s any) SyncIdentityStore {
	if s == nil {
		return nil
	}
	// asCapability, not a bare type assertion: a decorator that embeds the Store
	// INTERFACE hides every capability method (the server's own store was
	// decorated that way until 07-S3). See store_capability.go.
	if ss, ok := AsCapability[SyncIdentityStore](s); ok {
		return ss
	}
	return nil
}

// Compile-time assertion that *PebbleStore satisfies SyncIdentityStore, so a
// future signature drift on either side fails the build instead of only
// surfacing at AsSyncIdentityStore's first caller.
var _ SyncIdentityStore = (*PebbleStore)(nil)

// syncIDMintMu serializes the check-then-mint-then-write section of
// MintOrGetSyncID so two concurrent first-encounters of the same book cannot
// both mint a syncID and race the reverse-index write (mirrors the
// mergeSerializeMu idiom in internal/merge/serialize.go).
//
// It IS held across a pebble.Sync fsync — the commit is part of the section
// that has to be atomic — which is exactly why MintOrGetSyncID must not take it
// just to answer a lookup. Until 2026-09-08 it did, so every already-minted
// book on the ABS request path serialized process-wide behind one fsync-holding
// lock, competing with whatever the metadata apply job was minting at the time.
// Only a genuine first encounter reaches this lock now.
var syncIDMintMu sync.Mutex

// newSyncID mints a random UUIDv4 by hand via crypto/rand -- deliberately not
// using google/uuid, which is an indirect-only dependency today; promoting it
// to direct is reserved for a different task. The bit-twiddling below is what
// makes the string a valid UUIDv4 (version 4, variant 10) that satisfies
// Absorb's fixed-offset length check.
func newSyncID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // variant 10
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

func syncItemKey(syncID string) []byte {
	return []byte(fmt.Sprintf("sync_item:%s", syncID))
}

func syncItemBookKey(bookID string) []byte {
	return []byte(fmt.Sprintf("sync_item:book:%s", bookID))
}

// getSyncItem reads and unmarshals the sync_item:<syncID> record. Returns
// (nil, nil) on not-found, mirroring GetBookByID's convention.
func (p *PebbleStore) getSyncItem(syncID string) (*SyncItem, error) {
	value, closer, err := p.db.Get(syncItemKey(syncID))
	if err == pebble.ErrNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer closer.Close()

	var item SyncItem
	if err := json.Unmarshal(value, &item); err != nil {
		return nil, err
	}
	return &item, nil
}

// MintOrGetSyncID returns the durable syncID for bookID, minting a fresh one
// on first encounter and persisting both the SyncItem record and the reverse
// index in a single batch. Subsequent calls for the same bookID return the
// same syncID. This store is a pure key-value layer -- it does not validate
// that bookID refers to a real Book; that is the caller's job.
func (p *PebbleStore) MintOrGetSyncID(bookID string) (string, error) {
	if bookID == "" {
		return "", fmt.Errorf("bookID required")
	}

	// Fast path, deliberately OUTSIDE syncIDMintMu: a book that already has a
	// syncID needs no mutual exclusion, and on a warm library that is nearly
	// every call. See the syncIDMintMu comment for what taking the lock
	// unconditionally cost on the ABS request path.
	if id, found, err := p.GetSyncIDForBook(bookID); err != nil || found {
		return id, err
	}

	syncIDMintMu.Lock()
	defer syncIDMintMu.Unlock()

	// Re-check under the lock. Another goroutine can mint this book between the
	// unlocked miss above and this acquisition; without this the loser would
	// overwrite the winner's reverse index with a second syncID while the
	// winner's sync_item: record stayed live, splitting one book's durable
	// identity in two.
	existing, closer, err := p.db.Get(syncItemBookKey(bookID))
	if err == nil {
		id := string(existing)
		closer.Close()
		return id, nil
	}
	if err != pebble.ErrNotFound {
		return "", err
	}

	id, err := newSyncID()
	if err != nil {
		return "", err
	}
	item := SyncItem{
		SyncID:        id,
		CurrentBookID: bookID,
		CreatedAt:     time.Now(),
	}
	data, err := json.Marshal(item)
	if err != nil {
		return "", err
	}

	batch := p.db.NewBatch()
	if err := batch.Set(syncItemKey(id), data, nil); err != nil {
		batch.Close()
		return "", err
	}
	if err := batch.Set(syncItemBookKey(bookID), []byte(id), nil); err != nil {
		batch.Close()
		return "", err
	}
	if err := batch.Commit(pebble.Sync); err != nil {
		return "", err
	}
	return id, nil
}

// GetSyncIDForBook is a read-only point-get of the reverse index. It returns
// ("", false, nil) when bookID has no sync item yet -- "no sync item yet" is
// a normal state, not an error.
func (p *PebbleStore) GetSyncIDForBook(bookID string) (string, bool, error) {
	value, closer, err := p.db.Get(syncItemBookKey(bookID))
	if err == pebble.ErrNotFound {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	defer closer.Close()
	return string(value), true, nil
}

// ErrSyncRedirectChainBroken is returned by ResolveSyncItem when a merge
// redirect chain is dangling (points at a record that does not exist), cyclic,
// or longer than the hop cap. It is PERMANENT — retrying cannot fix it — so
// callers must tell it apart from an I/O error: a caller that treats it as
// retryable blocks every request that names the id, forever.
var ErrSyncRedirectChainBroken = errors.New("sync item redirect chain is broken (dangling, cyclic or too long)")

// ResolveSyncItem reads the sync_item:<syncID> record and follows RedirectTo
// chains left behind by merges until it reaches a live record (RedirectTo ==
// ""). It caps at 10 hops and tracks visited ids to guard against a cycle or
// runaway chain; hitting either returns an error instead of looping forever
// or returning stale data. Returns (nil, nil) if the starting syncID itself
// does not exist, mirroring GetBookByID's not-found convention.
func (p *PebbleStore) ResolveSyncItem(syncID string) (*SyncItem, error) {
	const maxHops = 10
	visited := make(map[string]bool, maxHops)

	current := syncID
	for range maxHops {
		if visited[current] {
			return nil, fmt.Errorf("%w: starting at %s", ErrSyncRedirectChainBroken, syncID)
		}
		visited[current] = true

		item, err := p.getSyncItem(current)
		if err != nil {
			return nil, err
		}
		if item == nil {
			if current == syncID {
				return nil, nil
			}
			return nil, fmt.Errorf("%w: starting at %s", ErrSyncRedirectChainBroken, syncID)
		}
		if item.RedirectTo == "" {
			return item, nil
		}
		current = item.RedirectTo
	}
	return nil, fmt.Errorf("%w: starting at %s", ErrSyncRedirectChainBroken, syncID)
}

// maxSyncAliases caps ListSyncAliases. The cap exists so a corrupt MergedFrom
// graph cannot turn one GET /api/me into an unbounded walk. Hitting it is an
// ERROR, not a truncation: the caller's list must be complete or fail
// (abs/userdata.go), and the bookmark and merge-follow paths fail outright.
//
// It must sit well above any real book's alias count. Merges were assumed to
// absorb "a handful" of losers, but the fragment-consolidation fixer retires
// every chapter file an old scan imported as its own book into the real book:
// on 2026-10-01 one apply gave American Gods 306 aliases and The Sunrise Land
// 272, and at the old cap of 256 every further retire failed to move its
// listening state and that book's bookmarks stopped loading. 4096 clears the
// largest multi-file books in the library by an order of magnitude while still
// bounding the walk (one point read per alias).
//
// A var, not a const, only so a test can lower it rather than build 4096 items.
var maxSyncAliases = 4096

// ErrSyncAliasLimit is returned by ListSyncAliases when the alias graph under
// one syncID exceeds maxSyncAliases.
var ErrSyncAliasLimit = errors.New("sync item alias graph exceeds the alias cap")

// ListSyncAliases returns the syncIDs of every merge loser that currently
// redirects, directly or through a chain, to syncID -- the ids a client may
// still hold for this item. syncID itself is not included. The result is
// sorted, and is nil when syncID has no aliases or does not exist.
//
// Only a LIVE item has aliases: when syncID itself redirects, it is an alias
// of something else and the answer is nil, so a caller expanding a list of rows
// attributes each alias to exactly one live item.
//
// It walks MergedFrom transitively (A merged into B, B merged into C: C's
// aliases are B and A; ResolveSyncItem cannot reach A from C because it only
// follows redirects forward). A MergedFrom entry is trusted only when that
// loser's RedirectTo still points back at the record that lists it:
// ClearSyncMerge removes both halves together, but a loser merged again
// elsewhere after the entry was written must not be reported as an alias of
// an item it no longer resolves to.
func (p *PebbleStore) ListSyncAliases(syncID string) ([]string, error) {
	visited := map[string]bool{syncID: true}
	var aliases []string
	queue := []string{syncID}
	for len(queue) > 0 {
		parent := queue[0]
		queue = queue[1:]
		item, err := p.getSyncItem(parent)
		if err != nil {
			return nil, err
		}
		if item == nil {
			continue
		}
		if parent == syncID && item.RedirectTo != "" {
			return nil, nil
		}
		for _, loser := range item.MergedFrom {
			if loser == "" || visited[loser] {
				continue
			}
			visited[loser] = true
			loserItem, err := p.getSyncItem(loser)
			if err != nil {
				return nil, err
			}
			if loserItem == nil || loserItem.RedirectTo != parent {
				continue
			}
			if len(aliases) >= maxSyncAliases {
				return nil, fmt.Errorf("%w: starting at %s", ErrSyncAliasLimit, syncID)
			}
			aliases = append(aliases, loser)
			queue = append(queue, loser)
		}
	}
	slices.Sort(aliases)
	return aliases, nil
}

// RepointSyncItem moves the reverse index from oldBookID to newBookID and
// updates the SyncItem record's CurrentBookID -- the untagged-move case,
// where a version-link mints a new Book ULID but the client-visible identity
// must survive. If oldBookID has no sync item yet, there is nothing to carry
// forward and this is a no-op (returns nil). This method has no caller yet;
// wiring it into the scanner's untagged-move/version-link path is out of
// scope for this task.
func (p *PebbleStore) RepointSyncItem(oldBookID, newBookID string) error {
	syncID, has, err := p.GetSyncIDForBook(oldBookID)
	if err != nil {
		return err
	}
	if !has {
		return nil
	}

	item, err := p.getSyncItem(syncID)
	if err != nil {
		return err
	}
	if item == nil {
		return fmt.Errorf("sync item %s referenced by reverse index but record missing", syncID)
	}
	item.CurrentBookID = newBookID
	data, err := json.Marshal(item)
	if err != nil {
		return err
	}

	batch := p.db.NewBatch()
	if err := batch.Delete(syncItemBookKey(oldBookID), nil); err != nil {
		batch.Close()
		return err
	}
	if err := batch.Set(syncItemBookKey(newBookID), []byte(syncID), nil); err != nil {
		batch.Close()
		return err
	}
	if err := batch.Set(syncItemKey(syncID), data, nil); err != nil {
		batch.Close()
		return err
	}
	return batch.Commit(pebble.Sync)
}

// RecordSyncMerge is the primitive the merge hook calls when loserBookID
// merges into winnerBookID. It ensures the winner has a syncID (merges can
// involve two books that never had one minted yet), redirects the loser's
// syncID to the winner's, and appends the loser's syncID to the winner's
// MergedFrom (deduplicated -- a merge can be retried).
//
// If the loser never had a client-visible identity (no sync item minted),
// this is a no-op: nothing to redirect.
//
// Idempotent: if the loser's record already redirects to the winner's
// syncID, this returns nil without touching either record again -- safe to
// re-run on a retried merge or a backfill sweep that re-touches the same
// pair.
//
// sync_item:book:<loserBookID> is deliberately left untouched, still
// pointing at loserSyncID -- a future lookup of the loser's (soft-deleted)
// book resolves to loserSyncID, and ResolveSyncItem follows the redirect to
// the winner. Deleting it would make a stale client request 404 instead of
// correctly resolving.
//
// It never closes a cycle. When the winner's own redirect chain already
// reaches the loser (the reverse edge a carry back the other way left, e.g.
// winner -> loser), recording loser -> winner would make ResolveSyncItem fail
// for both items for good (ErrSyncRedirectChainBroken). The winner is the
// book this merge keeps live, so its outgoing redirect is the stale link: it
// is cleared (the winner's own RedirectTo and its entry in that target's
// MergedFrom) in the same batch that records the new redirect. Two books that
// share one sync item are a no-op: a redirect to itself would break it.
func (p *PebbleStore) RecordSyncMerge(loserBookID, winnerBookID string) error {
	winnerSyncID, err := p.MintOrGetSyncID(winnerBookID)
	if err != nil {
		return err
	}

	loserSyncID, has, err := p.GetSyncIDForBook(loserBookID)
	if err != nil {
		return err
	}
	if !has {
		return nil
	}

	if loserSyncID == winnerSyncID {
		return nil
	}

	loserItem, err := p.getSyncItem(loserSyncID)
	if err != nil {
		return err
	}
	if loserItem == nil {
		return fmt.Errorf("sync item %s referenced by reverse index but record missing", loserSyncID)
	}

	winnerItem, err := p.getSyncItem(winnerSyncID)
	if err != nil {
		return err
	}
	if winnerItem == nil {
		return fmt.Errorf("sync item %s just minted/looked-up but record missing", winnerSyncID)
	}

	// Items this write changes, by sync id, so an item touched twice (the
	// loser when it is also the winner's stale redirect target) is written
	// once with both changes.
	changed := map[string]*SyncItem{}
	reaches, err := p.syncChainReaches(winnerSyncID, winnerItem, loserSyncID)
	if err != nil {
		return err
	}
	if reaches {
		staleID := winnerItem.RedirectTo
		stale := loserItem
		if staleID != loserSyncID {
			if stale, err = p.getSyncItem(staleID); err != nil {
				return err
			}
			if stale == nil {
				return fmt.Errorf("sync item %s (redirect target of %s) missing", staleID, winnerSyncID)
			}
		}
		winnerItem.RedirectTo = ""
		stale.MergedFrom = slices.DeleteFunc(stale.MergedFrom, func(s string) bool { return s == winnerSyncID })
		changed[winnerSyncID], changed[staleID] = winnerItem, stale
	}
	if loserItem.RedirectTo == winnerSyncID && len(changed) == 0 {
		// Already recorded.
		return nil
	}

	loserItem.RedirectTo = winnerSyncID
	if !slices.Contains(winnerItem.MergedFrom, loserSyncID) {
		winnerItem.MergedFrom = append(winnerItem.MergedFrom, loserSyncID)
	}
	changed[loserSyncID], changed[winnerSyncID] = loserItem, winnerItem

	batch := p.db.NewBatch()
	for id, item := range changed {
		data, err := json.Marshal(item)
		if err != nil {
			batch.Close()
			return err
		}
		if err := batch.Set(syncItemKey(id), data, nil); err != nil {
			batch.Close()
			return err
		}
	}
	return batch.Commit(pebble.Sync)
}

// syncChainReaches reports whether following RedirectTo from start (sync id
// startID) reaches target. The walk is bounded like ResolveSyncItem's. A
// chain that is already broken (dangling, cyclic, too long) without passing
// target reads false: RecordSyncMerge then writes as it always did, and
// only a cycle this write would close is prevented.
func (p *PebbleStore) syncChainReaches(startID string, start *SyncItem, target string) (bool, error) {
	const maxHops = 10
	visited := map[string]bool{startID: true}
	item := start
	for range maxHops {
		next := item.RedirectTo
		switch {
		case next == "":
			return false, nil
		case next == target:
			return true, nil
		case visited[next]:
			return false, nil
		}
		visited[next] = true
		var err error
		if item, err = p.getSyncItem(next); err != nil {
			return false, err
		}
		if item == nil {
			return false, nil
		}
	}
	return false, nil
}

// ClearSyncMerge is the exact reverse of RecordSyncMerge, for an undone
// combine: the loser's item stops redirecting to the winner and the loser's
// syncID leaves the winner's MergedFrom. Once the loser book is live again a
// kept redirect would send a client holding its libraryItemId to the other
// book, so undo must remove it.
//
// It only clears a redirect that points at THIS winner. A loser redirecting
// somewhere else (merged again after the undo target was recorded) is left
// alone, and a loser with no syncID or no redirect is a no-op, so a retried
// undo is safe.
func (p *PebbleStore) ClearSyncMerge(loserBookID, winnerBookID string) error {
	loserSyncID, has, err := p.GetSyncIDForBook(loserBookID)
	if err != nil || !has {
		return err
	}
	winnerSyncID, hasW, err := p.GetSyncIDForBook(winnerBookID)
	if err != nil || !hasW {
		return err
	}
	loserItem, err := p.getSyncItem(loserSyncID)
	if err != nil {
		return err
	}
	if loserItem == nil || loserItem.RedirectTo != winnerSyncID {
		return nil
	}
	winnerItem, err := p.getSyncItem(winnerSyncID)
	if err != nil {
		return err
	}
	if winnerItem == nil {
		return fmt.Errorf("sync item %s referenced by reverse index but record missing", winnerSyncID)
	}

	return p.unlinkSyncRedirect(loserSyncID, loserItem, winnerSyncID, winnerItem)
}

// unlinkSyncRedirect writes both halves of an un-merge in one batch: the
// loser's item stops redirecting, and the loser's syncID leaves the winner's
// MergedFrom (ListSyncAliases trusts an entry only while both halves agree).
func (p *PebbleStore) unlinkSyncRedirect(loserSyncID string, loserItem *SyncItem, winnerSyncID string, winnerItem *SyncItem) error {
	loserItem.RedirectTo = ""
	winnerItem.MergedFrom = slices.DeleteFunc(winnerItem.MergedFrom, func(s string) bool { return s == loserSyncID })
	loserData, err := json.Marshal(loserItem)
	if err != nil {
		return err
	}
	winnerData, err := json.Marshal(winnerItem)
	if err != nil {
		return err
	}
	batch := p.db.NewBatch()
	if err := batch.Set(syncItemKey(loserSyncID), loserData, nil); err != nil {
		batch.Close()
		return err
	}
	if err := batch.Set(syncItemKey(winnerSyncID), winnerData, nil); err != nil {
		batch.Close()
		return err
	}
	return batch.Commit(pebble.Sync)
}

// ClearSyncRedirect removes whatever merge redirect loserBookID's sync item
// carries, the reverse of RecordSyncMerge for a merge loser restored from the
// trash as a book of its own. Unlike ClearSyncMerge it does not need the
// winner: a combine's absorbed shell and a MergeBooks loser never record
// MergedIntoBookID, so the redirect is the only link back.
//
// winnerBookID is the book the redirect's target item names (its
// CurrentBookID), for the caller's log and for RecordSyncMerge to put the
// redirect back if the restore that asked for this fails. cleared is false,
// with a nil error, when the book has no sync item or its item does not
// redirect.
//
// A redirect whose target record is missing, or that names its own item, is
// cleared too, with winnerBookID "": there is no winner whose MergedFrom could
// disagree. Until 2026-12-27 a missing target was an error, so the redirect
// that made an item answer 404 (ErrSyncRedirectChainBroken) was the one that
// could never be removed (issue #5727).
//
// It removes exactly one link: the loser's own redirect and its entry in that
// winner's MergedFrom. Other losers of the same winner keep redirecting to it.
// In a chain A -> B -> C, clearing B makes B a live item again: B stops
// resolving to C and leaves C's aliases, and A, whose redirect still names B,
// now resolves to B and is listed as B's alias, not C's. A client holding A's
// id therefore lands on the restored B, the book A was merged into, rather
// than on C.
func (p *PebbleStore) ClearSyncRedirect(loserBookID string) (winnerBookID string, cleared bool, err error) {
	loserSyncID, has, err := p.GetSyncIDForBook(loserBookID)
	if err != nil || !has {
		return "", false, err
	}
	loserItem, err := p.getSyncItem(loserSyncID)
	if err != nil {
		return "", false, err
	}
	if loserItem == nil || loserItem.RedirectTo == "" {
		return "", false, nil
	}
	winnerSyncID := loserItem.RedirectTo
	winnerItem, err := p.getSyncItem(winnerSyncID)
	if err != nil {
		return "", false, err
	}
	if winnerItem == nil || winnerSyncID == loserSyncID {
		loserItem.RedirectTo = ""
		loserItem.MergedFrom = slices.DeleteFunc(loserItem.MergedFrom, func(s string) bool { return s == loserSyncID })
		data, err := json.Marshal(loserItem)
		if err != nil {
			return "", false, err
		}
		if err := p.db.Set(syncItemKey(loserSyncID), data, pebble.Sync); err != nil {
			return "", false, err
		}
		return "", true, nil
	}
	if err := p.unlinkSyncRedirect(loserSyncID, loserItem, winnerSyncID, winnerItem); err != nil {
		return "", false, err
	}
	return winnerItem.CurrentBookID, true, nil
}
