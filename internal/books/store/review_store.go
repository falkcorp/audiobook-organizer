// file: internal/books/store/review_store.go
// guid: 4f2c8a91-6b3d-4e57-9a02-8d1f5c7e3b40

package store

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/cockroachdb/pebble/v2"
)

// ─── Review-queue store (PR-A1) ──────────────────────────────────────────────
//
// A generic, producer-agnostic queue of items flagged for a human decision. v1
// producer is the regroup op (Track B); A1 is pure infra. The design mirrors the
// dedup candidate store's Status/secondary-index pattern (embedding_store.go) but
// lives in its own keyspace so the two never overload each other.
//
// Key-space layout (PebbleDB):
//
//	review_item:r:<id>                     → ReviewItem JSON  (the record)
//	review_item:status:<status>:<id>       → empty            (status secondary index)
//	review_item:dedupkey:<dedupKey>        → <id>             (idempotency index)
//
// Records live under the "r:" sub-prefix so a full-record scan (prefix
// "review_item:r:") never collides with the "status:" / "dedupkey:" indexes —
// exactly the dedup:r: / dedup:s: split.
//
// Unlike the dedup status index, this keyspace is greenfield: the status index
// is authoritative from the very first row, so there is no build-flag /
// fail-open-to-full-scan machinery. A status-filtered list/count trusts the
// index directly (still re-checking the record's status on point-read to guard
// against a concurrent status change racing the scan).
const (
	reviewItemRecPfx    = "review_item:r:"
	reviewItemStatusPfx = "review_item:status:"
	reviewItemDedupPfx  = "review_item:dedupkey:"
)

// Review item status values (stringly-typed, matching dedup/house style).
const (
	ReviewStatusPending  = "pending"
	ReviewStatusApproved = "approved"
	ReviewStatusRejected = "rejected"
	ReviewStatusApplied  = "applied"
	// ReviewStatusApplying is a transient claim held while an apply handler runs
	// (review_claim.go). It is never a decision a human makes.
	ReviewStatusApplying = "applying"
	// ReviewStatusNeedsAttention is where an operator puts an item whose
	// interrupted apply they gave up on (AbandonReviewItemClaim): the apply may have
	// changed part of the library, so the item is out of the pending queue, out of
	// every automatic path (a re-scan and the reconcile leave non-pending items
	// alone), and waits for a human who has looked at the library to record what is
	// true. ApplyAbandonedAction says which apply was abandoned.
	ReviewStatusNeedsAttention = "needs_attention"
)

// ReviewItem is one thing the system has flagged for a human decision.
//
// DedupKey is the STABLE upsert target — a normalized hash of (Kind, FolderRef)
// computed by the producer. Re-running a producer's scan UPSERTs by DedupKey so
// the same folder never piles up duplicate rows and a prior human decision
// (rejected) is never resurfaced. See UpsertReviewItem for the exact idempotency
// contract.
type ReviewItem struct {
	ID        string    `json:"id"`         // ULID
	Kind      string    `json:"kind"`       // e.g. "regroup.multidisc", "regroup.anthology"
	DedupKey  string    `json:"dedup_key"`  // STABLE: hash(Kind + FolderRef) — upsert target
	FolderRef string    `json:"folder_ref"` // grandparent folder path this hold is about
	Status    string    `json:"status"`     // pending | approved | rejected | applied | applying (transient claim) | needs_attention
	Summary   string    `json:"summary"`    // one-line human label
	Payload   string    `json:"payload"`    // JSON blob: folder, listing, proposed action, member IDs, ...
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`

	// ChosenAction is the action a HUMAN decided on when this item was approved —
	// an itunesservice.Action* string ("combine", "separate", "version-group", …).
	// Empty on a pending item, and empty on every item approved before 2026-08-06.
	//
	// 🔴 THIS FIELD IS WHY AN OVERRIDE SURVIVES. The classifier's suggestion lives in
	// Payload.recommendedAction; this records what the reviewer actually picked, which
	// may DISAGREE with it. Without it, approving a `combine` hold as `separate` wrote
	// nothing but status="approved", and the later apply — which re-resolves the action
	// when the hold is approved again after review_apply_enabled is flipped — would
	// read the payload back
	// and merge exactly the books the human said to keep apart. The combine apply path
	// hard-deletes the absorbed Book rows, so that is unrecoverable.
	//
	// Additive and never backfilled: an empty value means "no human choice recorded",
	// and readers fall back to the payload recommendation, which for a pre-2026-08-06
	// hold resolves to insufficient-evidence — the fail-closed direction.
	//
	// Written by DecideReviewItem, FinishReviewItemApply (which records the claimed
	// action) and AbandonReviewItemClaim (which records the abandoned action, so a
	// later approve with no explicit action re-runs it), never cleared: a
	// status-only decision and a release leave it alone, so no later transition can
	// erase the decision it is carrying out. A claim does NOT record it: a first run
	// that failed having written nothing is released back to its old status, and an
	// override must not outlive an apply that never happened (the claim's own
	// ApplyClaimAction carries it until the apply is finished, released, held or
	// abandoned).
	ChosenAction string `json:"chosen_action,omitempty"`

	// The apply claim (review_claim.go). They are set together when a claim moves
	// the item to "applying" and cleared together when FinishReviewItemApply,
	// ReleaseReviewItemClaim or AbandonReviewItemClaim moves it out; nothing else
	// writes them. The one partial write: HoldReviewItemClaim (a failed re-run's
	// release, or a failed first run that may have written) blanks the token and
	// instance and keeps the rest, leaving a claim no process holds.
	//
	// ApplyClaimedFrom is the status before the claim, which a release goes back to.
	// ApplyClaimAction is the action being applied: the finish records it as
	// ChosenAction, and a takeover after a restart must re-run that same action.
	// ApplyClaimToken names the one claim allowed to finish or release the item.
	// ApplyClaimInstance is the claiming store handle's instance id; a claim whose id
	// is blank or not the running process's is held by no running process.
	ApplyClaimedFrom   string `json:"apply_claimed_from,omitempty"`
	ApplyClaimAction   string `json:"apply_claim_action,omitempty"`
	ApplyClaimToken    string `json:"apply_claim_token,omitempty"`
	ApplyClaimInstance string `json:"apply_claim_instance,omitempty"`
	// ApplyClaimRerun is true on a claim that took over an interrupted one: its
	// apply is a re-run over a library the first run may have changed. Releasing
	// such a claim does not hand the item back (see ReleaseReviewItemClaim). A first
	// run held after a failure that may have written (HoldReviewItemClaim) is not
	// marked: its retry is the takeover that sets this.
	ApplyClaimRerun bool `json:"apply_claim_rerun,omitempty"`

	// ApplyAbandonedAction is the action of an interrupted apply an operator
	// abandoned (AbandonReviewItemClaim, status needs_attention). Kept so whoever
	// inspects the library knows which change may be half done; cleared when the item
	// is next decided or applied.
	ApplyAbandonedAction string `json:"apply_abandoned_action,omitempty"`
}

// ReviewFilter controls ListReviewItems / list-by-status queries.
type ReviewFilter struct {
	Status string
	Kind   string
	// Search is a case-insensitive substring narrowing applied BEFORE the total
	// is taken and before the page is cut, so `total` means "matches" and not
	// "matches on the page the caller happened to ask for". Empty means no
	// narrowing. See reviewSearchMatches for what it looks at and why.
	Search string
	// HiddenBookIDs are the books the caller may not see: an item whose payload
	// names one, or cannot be decoded, is left out before the total is taken.
	// Nil hides nothing.
	HiddenBookIDs map[string]struct{}
	// Keep, when set, leaves out every item it returns false for, before the
	// total is taken: a narrowing by something only the caller can read out of
	// the payload.
	Keep   func(ReviewItem) bool
	Limit  int
	Offset int
}

// ReviewKindStat holds a count for one (Kind, Status) grouping.
type ReviewKindStat struct {
	Kind   string `json:"kind"`
	Status string `json:"status"`
	Count  int    `json:"count"`
}

func reviewItemRecKey(id string) []byte { return []byte(reviewItemRecPfx + id) }

func reviewItemStatusKey(status, id string) []byte {
	return []byte(reviewItemStatusPfx + status + ":" + id)
}

func reviewItemDedupIdxKey(dedupKey string) []byte {
	return []byte(reviewItemDedupPfx + dedupKey)
}

// getReviewItem is the internal point-read; returns (nil, nil) when not found.
func (p *PebbleStore) getReviewItem(id string) (*ReviewItem, error) {
	val, closer, err := p.db.Get(reviewItemRecKey(id))
	if err == pebble.ErrNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get review item %s: %w", id, err)
	}
	var item ReviewItem
	unmarshalErr := json.Unmarshal(val, &item)
	closer.Close()
	if unmarshalErr != nil {
		return nil, fmt.Errorf("unmarshal review item %s: %w", id, unmarshalErr)
	}
	return &item, nil
}

// UpsertReviewItem inserts or idempotently updates a review item keyed by its
// stable DedupKey. It is the producer entry point.
//
// Idempotency contract (the critical invariant — a re-scan must be a no-op for
// already-decided items):
//
//   - New DedupKey → create a fresh row (ULID assigned if item.ID is empty),
//     Status pending, CreatedAt = UpdatedAt = now.
//   - Existing DedupKey, current Status == "pending" → update Summary and Payload
//     (and UpdatedAt) only when either differs from the stored row; byte-identical
//     input is a full no-op that leaves UpdatedAt alone. UpdatedAt is the stamp
//     callers send back as if_updated_at, so a regroup run that re-emits an
//     unchanged hold must not invalidate every row a reviewer has open.
//     Kind/FolderRef/CreatedAt/Status are preserved (Kind and
//     FolderRef are what DedupKey hashes, so they cannot legitimately change).
//   - Existing DedupKey, current Status != "pending" (approved/rejected/applied)
//     → FULL no-op: the stored row (including UpdatedAt) is returned untouched, so
//     a re-scan never un-rejects a rejected hold or re-summarizes a decided one.
//
// The dedupkey → id index is written once on create and never deleted in A1, so
// "rejected is remembered": a rejected folder stays rejected across re-scans.
//
// Upsert is a PRODUCER entry point and writes no status but pending: an item.Status
// other than "" or pending is refused (statuses are written only by DecideReviewItem
// and the apply claim, review_claim.go), because a row inserted as applied or
// approved would be a decision no reviewer made.
func (p *PebbleStore) UpsertReviewItem(item ReviewItem) (ReviewItem, error) {
	if item.DedupKey == "" {
		return ReviewItem{}, fmt.Errorf("review item: DedupKey is required for upsert")
	}
	if item.Kind == "" {
		return ReviewItem{}, fmt.Errorf("review item: Kind is required")
	}
	if item.Status != "" && item.Status != ReviewStatusPending {
		return ReviewItem{}, fmt.Errorf("review item %s: a producer upsert writes only pending items, not %q "+
			"(statuses are written by DecideReviewItem and the apply claim)", item.DedupKey, item.Status)
	}

	// Serialize upserts so two producers writing the same DedupKey concurrently
	// cannot both miss the index and create duplicate rows.
	p.reviewMu.Lock()
	defer p.reviewMu.Unlock()

	// Look up the existing row by DedupKey.
	idxVal, idxCloser, err := p.db.Get(reviewItemDedupIdxKey(item.DedupKey))
	if err != nil && err != pebble.ErrNotFound {
		return ReviewItem{}, fmt.Errorf("review item dedupkey lookup: %w", err)
	}
	now := time.Now().UTC()

	if err == pebble.ErrNotFound {
		// New row.
		id := item.ID
		if id == "" {
			id, err = newULID()
			if err != nil {
				return ReviewItem{}, fmt.Errorf("review item: generate id: %w", err)
			}
		}
		rec := ReviewItem{
			ID:        id,
			Kind:      item.Kind,
			DedupKey:  item.DedupKey,
			FolderRef: item.FolderRef,
			Status:    ReviewStatusPending,
			Summary:   item.Summary,
			Payload:   item.Payload,
			CreatedAt: now,
			UpdatedAt: now,
		}
		data, err := json.Marshal(rec)
		if err != nil {
			return ReviewItem{}, fmt.Errorf("marshal review item: %w", err)
		}
		b := p.db.NewBatch()
		defer b.Close()
		if err := b.Set(reviewItemRecKey(id), data, nil); err != nil {
			return ReviewItem{}, err
		}
		if err := b.Set(reviewItemDedupIdxKey(rec.DedupKey), []byte(id), nil); err != nil {
			return ReviewItem{}, err
		}
		if err := b.Set(reviewItemStatusKey(rec.Status, id), nil, nil); err != nil {
			return ReviewItem{}, err
		}
		if err := b.Commit(pebble.Sync); err != nil {
			return ReviewItem{}, err
		}
		p.noteChapterRefusalWrite(rec.Kind)
		return rec, nil
	}

	// Existing row.
	existingID := string(idxVal)
	idxCloser.Close()
	existing, err := p.getReviewItem(existingID)
	if err != nil {
		return ReviewItem{}, err
	}
	if existing == nil {
		// Dangling dedupkey index (record gone). Treat as a fresh insert reusing
		// the mapped ID so the index and record reconverge.
		rec := ReviewItem{
			ID:        existingID,
			Kind:      item.Kind,
			DedupKey:  item.DedupKey,
			FolderRef: item.FolderRef,
			Status:    ReviewStatusPending,
			Summary:   item.Summary,
			Payload:   item.Payload,
			CreatedAt: now,
			UpdatedAt: now,
		}
		data, err := json.Marshal(rec)
		if err != nil {
			return ReviewItem{}, fmt.Errorf("marshal review item: %w", err)
		}
		b := p.db.NewBatch()
		defer b.Close()
		if err := b.Set(reviewItemRecKey(existingID), data, nil); err != nil {
			return ReviewItem{}, err
		}
		if err := b.Set(reviewItemStatusKey(rec.Status, existingID), nil, nil); err != nil {
			return ReviewItem{}, err
		}
		if err := b.Commit(pebble.Sync); err != nil {
			return ReviewItem{}, err
		}
		p.noteChapterRefusalWrite(rec.Kind)
		return rec, nil
	}

	// A decided item is never touched by a re-scan — full no-op.
	if existing.Status != ReviewStatusPending {
		return *existing, nil
	}

	// Pending item: refresh only the mutable presentation fields, and only when one
	// changed. An identical refresh would still move UpdatedAt, and every
	// if_updated_at a reviewer holds for this row would then answer 409 after each
	// regroup run although nothing about the hold changed.
	if existing.Summary == item.Summary && existing.Payload == item.Payload {
		return *existing, nil
	}
	existing.Summary = item.Summary
	existing.Payload = item.Payload
	existing.UpdatedAt = now
	data, err := json.Marshal(existing)
	if err != nil {
		return ReviewItem{}, fmt.Errorf("marshal review item: %w", err)
	}
	// Status is unchanged (still pending) so the status index needs no update.
	if err := p.db.Set(reviewItemRecKey(existing.ID), data, pebble.Sync); err != nil {
		return ReviewItem{}, err
	}
	// The refresh rewrote a pending refusal's summary and payload (a new attempted
	// source or reason), which the chapter review queue shows. A refresh that
	// changed nothing returned above without writing, so it does not move the
	// generation.
	p.noteChapterRefusalWrite(existing.Kind)
	return *existing, nil
}

// GetReviewItem retrieves a single review item by ID. Returns (nil, nil) when
// not found.
func (p *PebbleStore) GetReviewItem(id string) (*ReviewItem, error) {
	return p.getReviewItem(id)
}

// ListReviewItems returns a paginated slice of review items matching the filter,
// plus the total count of matches (before pagination). Results are ordered
// newest-first (CreatedAt desc, ID desc tie-break) so the freshest holds surface
// at the top of the queue.
//
// When f.Status != "" the status secondary index drives the scan; otherwise a
// full record scan is used. The Kind filter is always applied in Go.
func (p *PebbleStore) ListReviewItems(f ReviewFilter) ([]ReviewItem, int, error) {
	var all []ReviewItem
	var err error
	if f.Status != "" {
		all, err = p.listReviewItemsByStatusIndex(f.Status)
	} else {
		all, err = p.listAllReviewItems()
	}
	if err != nil {
		return nil, 0, err
	}

	// Apply the Kind filter (status is already satisfied by the chosen scan).
	if f.Kind != "" {
		filtered := all[:0:0]
		for _, it := range all {
			if it.Kind == f.Kind {
				filtered = append(filtered, it)
			}
		}
		all = filtered
	}

	if f.HiddenBookIDs != nil {
		all = slices.DeleteFunc(all, func(it ReviewItem) bool { return ReviewItemNamesAny(it, f.HiddenBookIDs) })
	}

	if f.Keep != nil {
		all = slices.DeleteFunc(all, func(it ReviewItem) bool { return !f.Keep(it) })
	}

	// Apply Search in the same place, for the same reason: both must narrow the
	// set BEFORE `total` is taken, or the caller gets a count that describes a
	// different set than the rows beside it.
	if needle := strings.ToLower(strings.TrimSpace(f.Search)); needle != "" {
		filtered := all[:0:0]
		// 🔴 NO CORRUPTION COUNTER HERE, AND THAT IS THE CONSIDERED ANSWER.
		//
		// An undecodable payload still matches, on raw text (see
		// reviewPayloadValuesContain), and it does mean a corrupt row -- so
		// counting them from this loop and logging the total is the obvious
		// move. It was written, and it is wrong, because THE NUMBER IT PRODUCES
		// IS NOT A PROPERTY OF THE DATA:
		//
		//   - reviewSearchMatches returns on the first column hit, so a corrupt
		//     payload on a row that matched by summary is never decoded and never
		//     counted. It is blind exactly for the rows the search returns.
		//   - The count therefore depends on the NEEDLE. `q=a` short-circuits on
		//     columns almost everywhere and reports near zero; `q=zephyr` reaches
		//     the payload far more often and reports a large number. Same
		//     library, a different "corruption level" per keystroke.
		//
		// An operator reading that log would draw a conclusion the data does not
		// support, which is worse than not logging: a blind instrument reads the
		// same whether the thing it watches is fine or broken. Corruption is a
		// property of the whole queue and belongs in an op that scans every
		// payload once, unbiased by a search term: that is
		// books.maintenance.review-hold-payload-check.
		for _, it := range all {
			if reviewSearchMatches(it, needle) {
				filtered = append(filtered, it)
			}
		}
		all = filtered
	}

	sort.Slice(all, func(i, j int) bool {
		if !all[i].CreatedAt.Equal(all[j].CreatedAt) {
			return all[i].CreatedAt.After(all[j].CreatedAt)
		}
		return all[i].ID > all[j].ID
	})

	total := len(all)
	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}
	start := min(max(f.Offset, 0), total)
	end := min(start+limit, total)
	return all[start:end], total, nil
}

// reviewSearchMatches reports whether one hold matches an already-lowercased,
// already-trimmed search needle.
//
// It matches the same things the reviewer can actually SEE: the hold's own
// columns, and the string VALUES inside its payload -- never the payload's JSON
// keys. Matching the raw payload text would be cheaper and is a superset, but it
// makes every hold match "folder", "title" and "files", because those are key
// names present in every payload. A search box that returns the whole queue for
// a word the reviewer can see on screen is worse than one that is slightly slow.
//
// 🔴 THE KIND LABEL IS DELIBERATELY ABSENT. The UI's searchTextFor also folds in
// labelForKind(kind) -- "Abridged / Unabridged editions" for regroup.version-group
// -- from REVIEW_KIND_LABELS, a frontend display map with no Go counterpart.
// Porting that table here to preserve one substring match would create exactly the
// two-copies-that-diverge defect this codebase has spent five refactors deleting,
// and a display string is the worst possible thing to duplicate into a backend: it
// changes for reasons that have nothing to do with the data. The kind DROPDOWN
// selects that bucket directly and is the better control for it.
//
// The cost, stated accurately rather than minimised: of the four known labels,
// only "Ambiguous folders" / regroup.ambiguous survives whole, and
// "Anthologies / collections" / regroup.anthology survives by stem. "Multi-disc
// groups" / regroup.multidisc survives only unhyphenated -- searching
// "multi-disc" no longer finds it. "Abridged / Unabridged editions" /
// regroup.version-group shares nothing at all and is lost entirely; that kind
// currently has zero pending holds.
func reviewSearchMatches(it ReviewItem, needle string) bool {
	// Ordered cheapest first: a hold that matches on its summary never pays for
	// the payload decode below.
	for _, field := range []string{it.Summary, it.FolderRef, it.Kind, it.DedupKey, it.ID} {
		if field == "" {
			continue
		}
		if strings.Contains(strings.ToLower(field), needle) {
			return true
		}
	}
	return reviewPayloadValuesContain(it.Payload, needle)
}

// reviewPayloadValuesContain matches a needle against the string values of a
// hold's payload JSON.
//
// An UNPARSEABLE payload falls back to a raw substring match rather than being
// skipped. A hold whose payload will not decode still renders in the list -- the
// frontend's parsePayload returns null and the row shows its summary -- so
// skipping it here would make a visible row unfindable, which is the one outcome
// a search box must never produce. The frontend's searchTextFor makes the same
// choice for the same reason.
func reviewPayloadValuesContain(payload, needle string) bool {
	if payload == "" {
		return false
	}
	var decoded any
	if json.Unmarshal([]byte(payload), &decoded) != nil {
		// 🔴 THIS ROW IS NOW MATCHED BY A DIFFERENT RULE THAN EVERY OTHER ROW.
		// Raw text matches JSON KEY NAMES, which the decoded path deliberately
		// does not -- so `q=folder` returns exactly the corrupt subset of the
		// queue and nothing else, and the reviewer cannot tell those rows from
		// real matches. That is accepted: the alternative is a row that renders
		// in the list and cannot be found, which is worse. The decode error is
		// NOT surfaced from here -- see the caller for why a count taken from
		// this path would be a blind instrument.
		return strings.Contains(strings.ToLower(payload), needle)
	}
	return jsonStringValuesContain(decoded, needle)
}

// ReviewItemNamesAny reports whether it is about any of the books in ids: a
// string value of its payload is one of them. The payload's shape is the
// producer's, so every value is looked at rather than one known field. A
// payload that does not decode counts as naming one: nobody can say it does
// not.
func ReviewItemNamesAny(it ReviewItem, ids map[string]struct{}) bool {
	if it.Payload == "" || len(ids) == 0 {
		return false
	}
	var decoded any
	if json.Unmarshal([]byte(it.Payload), &decoded) != nil {
		return true
	}
	return jsonNamesAny(decoded, ids)
}

func jsonNamesAny(v any, ids map[string]struct{}) bool {
	switch t := v.(type) {
	case string:
		_, ok := ids[t]
		return ok
	case map[string]any:
		for k, item := range t {
			if _, ok := ids[k]; ok || jsonNamesAny(item, ids) {
				return true
			}
		}
	case []any:
		for _, item := range t {
			if jsonNamesAny(item, ids) {
				return true
			}
		}
	}
	return false
}

// jsonStringValuesContain walks a decoded JSON value and reports whether any
// STRING leaf contains the needle. Numbers and booleans are not matched, which
// mirrors the frontend: searching "3" must not return every hold that happens to
// carry a disc number 3.
func jsonStringValuesContain(v any, needle string) bool {
	switch t := v.(type) {
	case string:
		return strings.Contains(strings.ToLower(t), needle)
	case map[string]any:
		for _, item := range t {
			if jsonStringValuesContain(item, needle) {
				return true
			}
		}
	case []any:
		for _, item := range t {
			if jsonStringValuesContain(item, needle) {
				return true
			}
		}
	}
	return false
}

func (p *PebbleStore) listAllReviewItems() ([]ReviewItem, error) {
	prefix := []byte(reviewItemRecPfx)
	iter, err := p.db.NewIter(&pebble.IterOptions{LowerBound: prefix, UpperBound: prefixUpperBound(prefix)})
	if err != nil {
		return nil, fmt.Errorf("list review items: %w", err)
	}
	defer iter.Close()

	var out []ReviewItem
	for iter.First(); iter.Valid(); iter.Next() {
		var item ReviewItem
		if err := json.Unmarshal(iter.Value(), &item); err != nil {
			continue
		}
		out = append(out, item)
	}
	return out, iter.Error()
}

func (p *PebbleStore) listReviewItemsByStatusIndex(status string) ([]ReviewItem, error) {
	prefix := []byte(reviewItemStatusPfx + status + ":")
	iter, err := p.db.NewIter(&pebble.IterOptions{LowerBound: prefix, UpperBound: prefixUpperBound(prefix)})
	if err != nil {
		return nil, fmt.Errorf("list review items by status: %w", err)
	}
	defer iter.Close()

	pfxLen := len(prefix)
	var out []ReviewItem
	for iter.First(); iter.Valid(); iter.Next() {
		id := string(iter.Key()[pfxLen:])
		item, err := p.getReviewItem(id)
		if err != nil {
			return nil, err
		}
		if item == nil {
			continue // dangling index row — tolerated, never an error.
		}
		// Re-check status: a status change that raced this scan could leave a
		// stale index row pointing at a now-different record.
		if item.Status != status {
			continue
		}
		out = append(out, *item)
	}
	return out, iter.Error()
}

// CountReviewItems returns the number of review items with the given status.
// A blank status counts every review item. The status index makes the common
// pending-count an O(k) index scan with no record reads.
func (p *PebbleStore) CountReviewItems(status string) (int, error) {
	var prefix []byte
	if status == "" {
		prefix = []byte(reviewItemRecPfx)
	} else {
		prefix = []byte(reviewItemStatusPfx + status + ":")
	}
	iter, err := p.db.NewIter(&pebble.IterOptions{LowerBound: prefix, UpperBound: prefixUpperBound(prefix)})
	if err != nil {
		return 0, fmt.Errorf("count review items: %w", err)
	}
	defer iter.Close()

	n := 0
	for iter.First(); iter.Valid(); iter.Next() {
		n++
	}
	return n, iter.Error()
}

// ReviewStatsByKind returns a per-(Kind, Status) breakdown of every review item,
// sorted by Kind then Status. Callers that want only the pending breakdown
// filter on Status == ReviewStatusPending.
func (p *PebbleStore) ReviewStatsByKind() ([]ReviewKindStat, error) {
	items, err := p.listAllReviewItems()
	if err != nil {
		return nil, err
	}
	type key struct{ kind, status string }
	counts := map[key]int{}
	for _, it := range items {
		counts[key{it.Kind, it.Status}]++
	}
	stats := make([]ReviewKindStat, 0, len(counts))
	for k, c := range counts {
		stats = append(stats, ReviewKindStat{Kind: k.kind, Status: k.status, Count: c})
	}
	sort.Slice(stats, func(i, j int) bool {
		if stats[i].Kind != stats[j].Kind {
			return stats[i].Kind < stats[j].Kind
		}
		return stats[i].Status < stats[j].Status
	})
	return stats, nil
}

// deleteReviewItemLocked removes item's record and all its index rows in one synced
// batch. Caller holds reviewMu and has just read item.
func (p *PebbleStore) deleteReviewItemLocked(item *ReviewItem) error {
	id := item.ID
	b := p.db.NewBatch()
	defer b.Close()
	if err := b.Delete(reviewItemRecKey(id), nil); err != nil {
		return err
	}
	if item.Status != "" {
		if err := b.Delete(reviewItemStatusKey(item.Status, id), nil); err != nil {
			return err
		}
	}
	if item.DedupKey != "" {
		if err := b.Delete(reviewItemDedupIdxKey(item.DedupKey), nil); err != nil {
			return err
		}
	}
	if err := b.Commit(pebble.Sync); err != nil {
		return err
	}
	p.noteChapterRefusalWrite(item.Kind)
	return nil
}

// ReviewStatusIndexRepair is the outcome of RebuildReviewStatusIndex.
//
// Stale and Missing are what the scan FOUND. They are removed/added only when
// Applied is true; on a dry run they are the counts an apply would act on, and
// the store itself is untouched.
type ReviewStatusIndexRepair struct {
	// ItemsScanned is the number of review_item:r: records read.
	ItemsScanned int `json:"items_scanned"`
	// IndexEntriesScanned is the number of review_item:status: rows read.
	IndexEntriesScanned int `json:"index_entries_scanned"`
	// StaleIndexEntries are index rows that name an item under a status the
	// item does not have — including rows for items that no longer exist.
	StaleIndexEntries int `json:"stale_index_entries"`
	// MissingIndexEntries are items with no index row under their stored status.
	MissingIndexEntries int `json:"missing_index_entries"`
	// Applied reports whether the stale/missing rows were actually written.
	Applied bool `json:"applied"`
}

// RebuildReviewStatusIndex reconciles the review_item:status:* secondary index
// against the review_item:r: records, which are the source of truth.
//
// An index row is STALE when the item it names is gone or is stored under a
// different status; an item is MISSING from the index when there is no row under
// its stored status. With apply=false the scan only counts; with apply=true the
// stale rows are deleted and the missing rows written in one synced batch.
//
// The whole scan-and-write runs under reviewMu so no decision, upsert or delete
// can interleave with it: a repair that raced a writer could re-add a row the
// writer had just correctly deleted. Every review-item writer now takes that
// mutex, so holding it here is what makes the result exact rather than a
// snapshot that was true at some point during the scan.
//
// Why this exists: the decision writer (SetReviewItemDecision, since replaced by
// DecideReviewItem) wrote the record and moved the index
// row WITHOUT the mutex until 2026-09-02, so two concurrent decisions on one item
// could leave it indexed under two statuses. Fixing the writer stops new damage;
// this is the route back for rows the old writer already left inconsistent.
func (p *PebbleStore) RebuildReviewStatusIndex(apply bool) (ReviewStatusIndexRepair, error) {
	p.reviewMu.Lock()
	defer p.reviewMu.Unlock()

	var res ReviewStatusIndexRepair

	// Source of truth: every record, keyed by ID, with the status it is stored
	// under. Items are never stored with an empty status (UpsertReviewItem
	// defaults it, DecideReviewItem refuses it), so an empty status here is
	// a record with nothing to index and no row it can be expected under.
	items, err := p.listAllReviewItems()
	if err != nil {
		return res, err
	}
	res.ItemsScanned = len(items)
	expected := make(map[string]string, len(items)) // id → stored status
	for _, it := range items {
		if it.Status == "" {
			continue
		}
		expected[it.ID] = it.Status
	}

	// The index as it actually is. Keys are review_item:status:<status>:<id>;
	// neither a status word nor a ULID contains ':', so the split is unambiguous.
	prefix := []byte(reviewItemStatusPfx)
	iter, err := p.db.NewIter(&pebble.IterOptions{LowerBound: prefix, UpperBound: prefixUpperBound(prefix)})
	if err != nil {
		return res, fmt.Errorf("rebuild review status index: scan: %w", err)
	}
	type idxRow struct{ status, id string }
	var stale []idxRow
	present := map[string]bool{} // id → an index row exists under the item's stored status
	for iter.First(); iter.Valid(); iter.Next() {
		res.IndexEntriesScanned++
		rest := string(iter.Key()[len(prefix):])
		sep := strings.LastIndex(rest, ":")
		if sep < 0 {
			// Not a well-formed row at all; it can never be matched by a lookup,
			// so it is stale by construction.
			stale = append(stale, idxRow{status: rest, id: ""})
			continue
		}
		row := idxRow{status: rest[:sep], id: rest[sep+1:]}
		if want, ok := expected[row.id]; ok && want == row.status {
			present[row.id] = true
			continue
		}
		stale = append(stale, row)
	}
	if err := iter.Error(); err != nil {
		_ = iter.Close()
		return res, fmt.Errorf("rebuild review status index: iterate: %w", err)
	}
	if err := iter.Close(); err != nil {
		return res, fmt.Errorf("rebuild review status index: close iterator: %w", err)
	}

	var missing []idxRow
	for id, status := range expected {
		if !present[id] {
			missing = append(missing, idxRow{status: status, id: id})
		}
	}
	res.StaleIndexEntries = len(stale)
	res.MissingIndexEntries = len(missing)

	if !apply || (len(stale) == 0 && len(missing) == 0) {
		return res, nil
	}

	b := p.db.NewBatch()
	defer b.Close()
	for _, row := range stale {
		var key []byte
		if row.id == "" {
			key = []byte(reviewItemStatusPfx + row.status)
		} else {
			key = reviewItemStatusKey(row.status, row.id)
		}
		if err := b.Delete(key, nil); err != nil {
			return res, fmt.Errorf("rebuild review status index: delete stale row: %w", err)
		}
	}
	for _, row := range missing {
		if err := b.Set(reviewItemStatusKey(row.status, row.id), nil, nil); err != nil {
			return res, fmt.Errorf("rebuild review status index: add missing row: %w", err)
		}
	}
	if err := b.Commit(pebble.Sync); err != nil {
		return res, fmt.Errorf("rebuild review status index: commit: %w", err)
	}
	res.Applied = true
	// The repair can add or remove the status-index row the chapter review queue
	// lists pending refusals by (ListReviewItems with a Status reads that index),
	// and it does not say which items it touched, so it moves the generation for
	// every kind. Only when it wrote: a dry run and a clean index change nothing.
	p.chapterGen.Add(1)
	return res, nil
}
