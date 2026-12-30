// file: internal/server/review_summary.go
// guid: faf68172-ea51-41f4-bf1a-051b51166335

package server

import (
	"context"
	"errors"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/dedup/unified"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
	reviewhandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/review"
)

// reviewSummarySources is the unified review queue's sections, in the order
// the queue shows them. Each counts the source its cards are listed from, by
// the same rule the list uses.
func (s *Server) reviewSummarySources() []reviewhandler.Source {
	return []reviewhandler.Source{
		{ID: "metadata", Count: s.countQueueMetadata},
		{ID: "needs_attention", Count: s.countQueueAttention},
		{ID: "dupes", Count: s.countQueueDupes},
		{ID: "regroup", Count: s.countQueueRegroup},
		{ID: "authors", Count: s.countQueueAuthors},
		{ID: "repairs", Count: s.countQueueRepairs, Warms: true},
		{ID: "held", Count: s.countQueueHeld},
	}
}

func notReady(section string, err error) reviewhandler.SectionCount {
	if errors.Is(err, handlers.ErrReviewNotReady) {
		return reviewhandler.Unavailable("building", "The match list is still loading after a restart.")
	}
	return reviewhandler.Failed(section, err)
}

func (s *Server) countQueueMetadata(ctx context.Context) reviewhandler.SectionCount {
	if s.metadataCacheH == nil {
		return reviewhandler.Disabled("not_configured", "Metadata matching is not set up.")
	}
	n, err := s.metadataCacheH.CountActionable(ctx)
	if err != nil {
		return notReady("metadata", err)
	}
	return reviewhandler.Counted(n)
}

// countQueueAttention is what broke and will not fix itself: applies that
// failed while running, and held items whose interrupted apply was abandoned.
func (s *Server) countQueueAttention(ctx context.Context) reviewhandler.SectionCount {
	held, err := s.countReviewItems(database.ReviewStatusNeedsAttention)
	if err != nil {
		return reviewhandler.Failed("needs_attention", err)
	}
	if s.metadataCacheH == nil {
		return reviewhandler.Counted(held)
	}
	stuck, err := s.metadataCacheH.CountStuckApplies(ctx)
	if err != nil {
		return notReady("needs_attention", err)
	}
	return reviewhandler.Counted(held + stuck)
}

func (s *Server) countQueueRegroup(context.Context) reviewhandler.SectionCount {
	n, err := s.countReviewItems(database.ReviewStatusPending)
	if err != nil {
		return reviewhandler.Failed("regroup", err)
	}
	return reviewhandler.Counted(n)
}

func (s *Server) countReviewItems(status string) (int, error) {
	store := s.storeForWiring()
	if store == nil {
		return 0, errors.New("the library store is not open")
	}
	stats, err := store.ReviewStatsByKind()
	if err != nil {
		return 0, err
	}
	return database.CountWaitingReviewItems(stats, status), nil
}

// countQueueDupes counts the pairs the scorer is certain about. The section is
// off until the owner turns it on: pairs of fragments used to score 100%, and
// one-tap merging must not be offered on those.
func (s *Server) countQueueDupes(context.Context) reviewhandler.SectionCount {
	if s.queueDupes == nil || !s.queueDupes() {
		return reviewhandler.Disabled("dupes_section_off", "Duplicate pairs are not in the queue yet. Review them in Dupes.")
	}
	if s.embeddingStore == nil {
		return reviewhandler.Disabled("not_configured", "Duplicate detection is not set up.")
	}
	_, total, err := s.embeddingStore.ListCandidates(database.CandidateFilter{
		EntityType: "book", Status: "pending", Band: unified.BandCertain, Limit: 1,
	})
	if err != nil {
		return reviewhandler.Failed("dupes", err)
	}
	return reviewhandler.Counted(total)
}

// countQueueAuthors counts the duplicate author and series groups of the last
// scans. The scans keep their result in memory, so after a restart or an author write
// there is nothing to count until keepAuthorGroups has run the author scan again.
func (s *Server) countQueueAuthors(context.Context) reviewhandler.SectionCount {
	if s.dedupCache == nil {
		return reviewhandler.Disabled("not_configured", "Duplicate scanning is not set up.")
	}
	n, scanned := 0, false
	if v, ok := s.dedupCache.Get("author-duplicates"); ok {
		scanned = true
		groups, _ := v["groups"].([]dedup.AuthorDedupGroup)
		for _, g := range groups {
			if authorGroupMergeable(g) {
				n++
			}
		}
	}
	if v, ok := s.dedupCache.Get("series-duplicates"); ok {
		scanned = true
		groups, _ := v["groups"].([]dedup.SeriesDupGroup)
		for _, g := range groups {
			if len(g.Series) > 1 {
				n++
			}
		}
	}
	if !scanned {
		return reviewhandler.Unavailable("needs_scan", "The author groups are being worked out again after a restart or a merge. They are back within a few minutes.")
	}
	return reviewhandler.Counted(n)
}

// authorGroupMergeable: the group is spellings of one person. A production
// company or a combined credit ("A / B") needs a different fix than a merge.
// The queue's cards use the same rule (web/src/components/inbox/names.ts).
func authorGroupMergeable(g dedup.AuthorDedupGroup) bool {
	return len(g.Variants) > 0 && !g.IsProductionCompany && len(g.SplitNames) == 0
}

func (s *Server) countQueueRepairs(ctx context.Context) reviewhandler.SectionCount {
	if s.repairsLaneH == nil {
		return reviewhandler.Disabled("not_configured", "Repairs are not set up.")
	}
	n, err := s.repairsLaneH.CountReady(ctx)
	if err != nil {
		return reviewhandler.Failed("repairs", err)
	}
	return reviewhandler.Counted(n)
}
