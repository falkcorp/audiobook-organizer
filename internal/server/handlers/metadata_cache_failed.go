// file: internal/server/handlers/metadata_cache_failed.go
// version: 1.0.0
// guid: 7c3e9b05-1d82-4a46-b9f7-e5a0c2d84b19
// last-edited: 2026-11-29

package handlers

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"

	"github.com/gin-gonic/gin"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/outcomes"
)

// failedChipPrefix starts the per-stage-group "failed" chips: failed_search,
// failed_apply, failed_files. A chip lists the in-scope books whose LATEST
// outcome at a stage of that group is a failure (internal/outcomes).
const failedChipPrefix = "failed_"

// failedChips are the chip values, one per outcomes group.
var failedChips = func() []string {
	out := make([]string, 0, len(outcomes.Groups))
	for _, g := range outcomes.Groups {
		out = append(out, failedChipPrefix+string(g))
	}
	return out
}()

// failedChipGroup is the group a failed_* chip names, or "" for any other chip.
func failedChipGroup(chip string) outcomes.Group {
	g, ok := strings.CutPrefix(chip, failedChipPrefix)
	if !ok {
		return ""
	}
	for _, k := range outcomes.Groups {
		if string(k) == g {
			return k
		}
	}
	return ""
}

// SetOutcomes installs the outcome ledger reader behind the failed chips. A nil
// reader leaves every failed chip at zero.
func (h *MetadataCacheHandler) SetOutcomes(r outcomes.Reader) { h.outcomes = r }

// failedIDs is the sorted ids of the books whose latest outcome in group is a
// failure. A read error is a logged zero, never a failed review response: the
// chips are an extra, and the rest of the panel must not depend on them.
func (h *MetadataCacheHandler) failedIDs(group outcomes.Group) []string {
	if h.outcomes == nil || group == "" {
		return nil
	}
	seen := map[string]struct{}{}
	for _, st := range outcomes.StagesOf(group) {
		m, err := h.outcomes.FailedBooks(st)
		if err != nil {
			metadataCacheLog.Warn("review: failed-chip read for stage %s: %v", st, err)
			continue
		}
		for id := range m {
			seen[id] = struct{}{}
		}
	}
	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// failedKey is a short stable digest of an id list, folded into a chip query's
// normalized key so the evaluation cache cannot serve a list built for another
// failure set.
func failedKey(ids []string) string {
	sum := sha256.Sum256([]byte(strings.Join(ids, ",")))
	return hex.EncodeToString(sum[:8])
}

// failedCounts is the summary's `failed` block: per group, the failed books
// that have a row in the panel and are in the library's default view. It is the
// size of the list the chip shows, because the chip lists the panel's in-scope
// rows filtered by the same set.
func (h *MetadataCacheHandler) failedCounts(set *reviewOverlay) gin.H {
	out := gin.H{}
	for _, g := range outcomes.Groups {
		ids := h.failedIDs(g)
		n := 0
		if len(ids) > 0 {
			want := make(map[string]struct{}, len(ids))
			for _, id := range ids {
				want[id] = struct{}{}
			}
			for i := range set.rows {
				row := &set.rows[i]
				if _, ok := want[row.sum.BookID]; ok && database.InLibraryDefaultView(row.book) {
					n++
				}
			}
		}
		out[string(g)] = n
	}
	return out
}
