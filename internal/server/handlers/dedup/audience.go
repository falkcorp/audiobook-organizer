// file: internal/server/handlers/dedup/audience.go
// guid: 564e92c7-da22-4a44-a0fd-67100c03926b

package deduphandler

import (
	"strconv"

	"github.com/gin-gonic/gin"

	"github.com/falkcorp/audiobook-organizer/internal/audience"
	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	"github.com/falkcorp/audiobook-organizer/internal/httputil"
)

// hiddenBooks is the books the caller may not see (internal/audience; nil for
// the owner), for the filters of this package's lists, counts and
// filter-scoped actions. On false the response is written.
func (h *Handler) hiddenBooks(c *gin.Context) (audiobooks.HiddenSet, bool) {
	hidden, err := audiobooks.HiddenFrom(c.Request.Context(), h.store)
	if err != nil {
		httputil.InternalError(c, "failed to read which books you can see", err)
		return nil, false
	}
	return hidden, true
}

// refuseHiddenBooks answers 404 and returns true when any of these ids is a
// book the caller may not see.
func (h *Handler) refuseHiddenBooks(c *gin.Context, ids ...string) bool {
	aud := audience.FromContext(c.Request.Context())
	if aud == audience.Everything {
		return false
	}
	for _, id := range ids {
		b, err := h.store.GetBookByID(id)
		if err != nil {
			httputil.InternalError(c, "failed to read which books you can see", err)
			return true
		}
		if b != nil && !aud.Allows(b) {
			httputil.RespondWithNotFound(c, "book", id)
			return true
		}
	}
	return false
}

// refuseHiddenCandidates is refuseHiddenBooks for pairs named by candidate id.
// Candidate ids are sequential, so a caller can name one no list showed them.
func (h *Handler) refuseHiddenCandidates(c *gin.Context, ids ...int64) bool {
	aud := audience.FromContext(c.Request.Context())
	if aud == audience.Everything {
		return false
	}
	for _, id := range ids {
		cand, err := h.embeddingStore.GetCandidateByID(id)
		if err != nil {
			httputil.InternalError(c, "failed to get candidate", err)
			return true
		}
		if cand == nil || cand.EntityType != "book" {
			continue
		}
		for _, bookID := range []string{cand.EntityAID, cand.EntityBID} {
			b, err := h.store.GetBookByID(bookID)
			if err != nil {
				httputil.InternalError(c, "failed to read which books you can see", err)
				return true
			}
			if b != nil && !aud.Allows(b) {
				httputil.RespondWithNotFound(c, "candidate", strconv.FormatInt(id, 10))
				return true
			}
		}
	}
	return false
}
