// file: internal/books/store/chapter_refusal.go
// guid: 3b9e0d71-6a42-4c85-b1f7-5d28c4e9a063

package store

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/falkcorp/audiobook-organizer/internal/chaptersource"
)

// ReviewKindChaptersRefused is the review-item Kind for a chapter set that
// failed verification and was NOT stored (plan 2026-12-01 ruling 6: "raise a
// review item showing the rejected set"). The book keeps its fallback chapters;
// this item is what makes the refusal visible and keeps the rejected set.
//
// It lives in the universal review queue rather than in a keyspace of its own:
// the queue already gives a stable DedupKey (a rejected refusal is remembered
// across re-runs), a pending-only delete, status handling and the /review deep
// links. Nothing here needs more than that.
const ReviewKindChaptersRefused = "chapters.refused"

// ReviewKindWaitsForDecision reports whether items of this kind are decided in the
// review queue, so whether its unscoped lists and counts hold them. A refused
// chapter list is a record, not a question: the book keeps the chapters it had,
// no review action applies to it, and a run can file one per book. Those are read
// through GET /chapters/review?reason=refused, or by naming the kind.
func ReviewKindWaitsForDecision(kind string) bool { return kind != ReviewKindChaptersRefused }

// CountWaitingReviewItems adds up the items of one status that the review queue
// lists, from a ReviewStatsByKind result.
func CountWaitingReviewItems(stats []ReviewKindStat, status string) int {
	n := 0
	for _, s := range stats {
		if s.Status == status && ReviewKindWaitsForDecision(s.Kind) {
			n += s.Count
		}
	}
	return n
}

// ChapterRefusalPayload is the JSON body of a chapters.refused review item.
type ChapterRefusalPayload struct {
	BookID string `json:"book_id"`
	// AttemptedSource is the source of the refused set: detected,
	// provider:<name>, or embedded.
	AttemptedSource string `json:"attempted_source"`
	// Reason is a short machine token (for example "boundary_match_below_threshold").
	Reason string `json:"reason"`
	// Boundaries is the rejected set with the per-boundary numbers the verifier
	// measured. It is opaque to the store: the verifier (C2) owns its shape.
	Boundaries json.RawMessage `json:"boundaries,omitempty"`
	RefusedAt  time.Time       `json:"refused_at"`
}

// ChapterRefusalStore raises and clears chapters.refused review items. It is a
// capability, resolved with AsCapability, and deliberately not on Store (no mock
// regeneration for a method with two callers).
type ChapterRefusalStore interface {
	// RaiseChapterRefusal files (or idempotently refreshes) the refusal item for
	// bookID. Re-raising a pending item updates its payload; re-raising one a
	// reviewer already decided is a no-op, so a rejected refusal stays rejected.
	RaiseChapterRefusal(payload ChapterRefusalPayload) (ReviewItem, error)
	// ClearChapterRefusal removes bookID's refusal item while it is still pending
	// and reports whether it did. Call it when a verified set is stored for the
	// book. A decided item is left alone.
	ClearChapterRefusal(bookID string) (bool, error)
}

var _ ChapterRefusalStore = (*PebbleStore)(nil)

// ChapterRefusalDedupKey is the stable upsert target for a book's refusal item:
// a hash of the kind and the book ID, the same shape every other producer uses.
func ChapterRefusalDedupKey(bookID string) string {
	sum := sha256.Sum256([]byte(ReviewKindChaptersRefused + "\x00" + bookID))
	return hex.EncodeToString(sum[:])
}

func (p *PebbleStore) RaiseChapterRefusal(payload ChapterRefusalPayload) (ReviewItem, error) {
	if strings.TrimSpace(payload.BookID) == "" {
		return ReviewItem{}, fmt.Errorf("chapter refusal: BookID is required")
	}
	if src := payload.AttemptedSource; !chaptersource.Valid(src) || src == chaptersource.Synthesized {
		return ReviewItem{}, fmt.Errorf("chapter refusal for %s: %q is not a source that can be refused", payload.BookID, src)
	}
	if payload.RefusedAt.IsZero() {
		payload.RefusedAt = time.Now().UTC()
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return ReviewItem{}, fmt.Errorf("chapter refusal for %s: encode payload: %w", payload.BookID, err)
	}
	item, err := p.UpsertReviewItem(ReviewItem{
		Kind:     ReviewKindChaptersRefused,
		DedupKey: ChapterRefusalDedupKey(payload.BookID),
		// FolderRef is the producer-scoped subject; for this kind it is the book ID.
		FolderRef: payload.BookID,
		Summary:   fmt.Sprintf("%s chapters refused: %s", payload.AttemptedSource, payload.Reason),
		Payload:   string(body),
	})
	return item, err
}

// noteChapterRefusalWrite bumps the chapter generation when a review item of the
// refusal kind was written, so the chapter review queue's cache sees it. It is
// called from inside each writer, after its commit: UpsertReviewItem (a new row, a
// re-inserted dangling row, a changed pending refresh), commitReviewItemLocked
// (every decision and apply-claim record write, review_claim.go) and
// deleteReviewItemLocked. RaiseChapterRefusal does not call it: it reaches the
// store only through UpsertReviewItem. RebuildReviewStatusIndex bumps for every
// kind itself, since it does not know which items it repaired. A review-item write
// added later must call this too, or the queue serves a stale refusal list until
// its TTL runs out.
func (p *PebbleStore) noteChapterRefusalWrite(kind string) {
	if kind == ReviewKindChaptersRefused {
		p.chapterGen.Add(1)
	}
}

func (p *PebbleStore) ClearChapterRefusal(bookID string) (bool, error) {
	val, closer, err := p.db.Get(reviewItemDedupIdxKey(ChapterRefusalDedupKey(bookID)))
	if err == pebble.ErrNotFound {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("chapter refusal for %s: dedup lookup: %w", bookID, err)
	}
	id := string(val)
	closer.Close()
	return p.DeleteReviewItemIfPending(id)
}
