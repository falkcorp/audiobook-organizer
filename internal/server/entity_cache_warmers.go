// file: internal/server/entity_cache_warmers.go
// guid: 3a9cb455-8b92-441a-abd9-319d13111a14

// entity_cache_warmers holds the non-HTTP author/series cache warmers invoked
// from server_lifecycle.go at startup. They stay *Server methods (calling the
// server-owned authorSeriesService and caches) and are intentionally NOT moved
// into the handlers/entities sub-package, which only owns HTTP handlers.

package server

import (
	"log/slog"
	"time"
)

// authorGroupsRefillEvery is how soon the duplicate author groups come back after an
// author write drops them. A scan takes seconds, but a repair that writes authors
// for an hour drops them all the time, so this is a ticker and not a reaction.
const authorGroupsRefillEvery = 5 * time.Minute

// Both warmers wait for the memdb warmup first (waitForMemdbWarmup). They start
// at boot, before memdb is published, and without the wait their book-file and
// count reads take the Pebble full-scan fallbacks -- ~11GB of allocation in the
// first three minutes on the production library, for caches memdb fills in
// milliseconds a moment later.

func (s *Server) warmAuthorsCache() {
	if s.Ops() == nil {
		return
	}
	if !s.waitForMemdbWarmup("authors") {
		return
	}
	slog.Info("authors pre-warming cache")
	result, err := s.authorSeriesService.ListAuthorsWithCounts()
	if err != nil {
		slog.Info("authors warm-up failed", "err", err)
		return
	}
	s.authorsCache.Set("all", result)
	slog.Info("authors cache warmed", "count", result.Count)
}

func (s *Server) warmSeriesCache() {
	if s.Ops() == nil {
		return
	}
	if !s.waitForMemdbWarmup("series") {
		return
	}
	slog.Info("series pre-warming cache")
	result, err := s.authorSeriesService.ListSeriesWithCounts()
	if err != nil {
		slog.Info("series warm-up failed", "err", err)
		return
	}
	s.seriesCache.Set("all", result)
	slog.Info("series cache warmed", "count", result.Count)
}

// keepAuthorGroups fills the duplicate author groups at boot and again whenever a
// write has dropped them. They live only in dedupCache, so without this the review
// queue's Authors section went empty after every restart and every merge until
// somebody pressed Scan. Series are left out: their scan finds thousands of groups,
// and the owner starts it by hand.
func (s *Server) keepAuthorGroups(every time.Duration) {
	if s.storeForWiring() == nil || s.dedupCache == nil {
		return
	}
	if !s.waitForMemdbWarmup("author-groups") {
		return
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if _, ok := s.dedupCache.Get("author-duplicates"); !ok {
			env := dedupScanEnv{Store: headDedupScan{s: s}, Cache: s.dedupCacheSink()}
			if _, err := authorDedupScanCore(s.bgCtx, env); err != nil && s.bgCtx.Err() == nil {
				slog.Warn("author groups refill failed", "err", err)
			}
		}
		select {
		case <-s.bgCtx.Done():
			return
		case <-t.C:
		}
	}
}
