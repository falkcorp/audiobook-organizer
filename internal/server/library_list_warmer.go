// file: internal/server/library_list_warmer.go
// guid: 7e8d9a0b-1c2d-3e4f-5a6b-7c8d9e0f1a2b

// Pre-warms svc.audiobookService.listCache by firing the queries the UI
// is most likely to hit on first load — library page (first few pages,
// title asc + desc), default plain list. Runs once at startup after
// memdb is published; otherwise the first user load eats the full
// pushdown + cache-miss cost (~3+ minutes on a 50K-book library).

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net/url"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"strconv"
	"strings"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/audience"
	audiobookspkg "github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	audiobookshandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/audiobooks"
)

// liveHeapMetric is the runtime/metrics sample the warmer guards read: the
// bytes of heap the most recent GC cycle marked live. Reading it does not stop
// the world (the old HeapAlloc read did, on every tick) and costs the process
// nothing: it is a counter the runtime already keeps.
const liveHeapMetric = "/gc/heap/live:bytes"

// readLiveHeapMB returns the live heap, in MB, as of the last GC cycle, and
// whether that number is usable. ok is false when the runtime does not export
// the metric or reports zero (no GC cycle has completed yet): a zero is "no
// measurement", never "an empty heap", so callers must skip their ceiling check
// rather than compare against it.
//
// The value only changes when a GC cycle finishes, so between cycles it is
// constant. That is intended: the guards ask "has the retained heap grown past
// the baseline", and garbage that is merely waiting to be collected does not
// answer that.
func readLiveHeapMB() (mb uint64, ok bool) {
	sample := []metrics.Sample{{Name: liveHeapMetric}}
	metrics.Read(sample)
	if sample[0].Value.Kind() != metrics.KindUint64 {
		return 0, false
	}
	b := sample[0].Value.Uint64()
	if b == 0 {
		return 0, false
	}
	return b / (1024 * 1024), true
}

// heapOverCeiling is the one comparison every warmer guard makes. An unusable
// reading (ok false) never trips the ceiling.
func heapOverCeiling(liveMB uint64, ok bool, ceilingMB uint64) bool {
	return ok && liveMB > ceilingMB
}

// warmerMemoryDeltaMB is how many MB of live heap above the baseline the
// warmers are allowed to add before they back off. Default 4096 (4GB).
// Tunable via config.AppConfig.ListWarmerHeapDeltaMB
// (LIST_WARMER_HEAP_DELTA_MB env var, with LIST_WARMER_MAX_HEAP_MB accepted
// as a legacy alias -- see viper.BindEnv in InitConfig).
//
// The baseline is the live heap (/gc/heap/live:bytes: bytes the last GC cycle
// marked reachable) read right after memdb is published, so the delta measures
// growth of RETAINED memory. Transient garbage never moves that metric: the
// trickle's list queries allocate only a few MB each (measured 2026-10-14:
// 0.77GB of allocation across ~180 queries, ~4MB apiece, and the runtime
// reclaims it on its own schedule), so the 4GB default is headroom for other
// work growing the retained heap -- chromem hydrate, dedup, embedding caches --
// not an estimate of what the warmer itself allocates.
//
// The delta alone cannot be trusted as the ceiling. Production's settled
// baseline is ~5.9GiB, so baseline+4096MB is ~10GiB, above its 9GiB GOMEMLIMIT:
// the runtime would be thrashing GC against its own limit long before the guard
// tripped, which made the guard inert. heapCeilingMB therefore clamps the
// ceiling to warmerMemLimitCapPercent of the memory limit.
func warmerMemoryDeltaMB() uint64 {
	if n := config.Snapshot().ListWarmerHeapDeltaMB; n > 0 {
		return uint64(n)
	}
	return 4096
}

// warmerMemLimitCapPercent is the share of the process memory limit
// (GOMEMLIMIT / debug.SetMemoryLimit) the warmers' live-heap ceiling may reach.
// Above it the collector is already working hard to stay under the limit, and a
// warm-up query is not worth adding to that.
const warmerMemLimitCapPercent = 80

// currentMemoryLimitBytes reports the process memory limit. A negative argument
// to debug.SetMemoryLimit reads the limit without changing it. With no limit
// configured it returns math.MaxInt64.
func currentMemoryLimitBytes() int64 {
	return debug.SetMemoryLimit(-1)
}

// heapCeilingMB is the live-heap ceiling both warmer guards (eager and trickle)
// enforce: min(baseline+delta, warmerMemLimitCapPercent of the memory limit).
// The clamp is skipped when no limit is set (math.MaxInt64, or a non-positive
// value the runtime never reports as a real limit), leaving baseline+delta.
// memLimitBytes is a parameter so tests can script it.
func heapCeilingMB(baselineMB, deltaMB uint64, memLimitBytes int64) uint64 {
	ceiling := baselineMB + deltaMB
	if memLimitBytes <= 0 || memLimitBytes == math.MaxInt64 {
		return ceiling
	}
	limitCapMB := uint64(memLimitBytes) / (1024 * 1024) * warmerMemLimitCapPercent / 100
	return min(ceiling, limitCapMB)
}

// warmerTrickleInterval is the gap between trickle ticks. Default 10s
// → ~30 min to drain a 180-query backlog. Tunable via
// config.AppConfig.ListWarmerTrickleIntervalMS (LIST_WARMER_TRICKLE_INTERVAL_MS
// env var).
func warmerTrickleInterval() time.Duration {
	if n := config.Snapshot().ListWarmerTrickleIntervalMS; n >= 500 {
		return time.Duration(n) * time.Millisecond
	}
	return 10 * time.Second
}

// buildListCacheRawQuery constructs the URL.RawQuery string in the exact
// order/format the React UI's URLSearchParams emits in getBooks(). Must
// match web/src/services/api.ts:getBooks line-for-line or the cache key
// won't collide with what the handler computes from c.Request.URL.RawQuery.
func buildListCacheRawQuery(limit, offset int, f audiobookspkg.ListFilters) string {
	var parts []string
	add := func(k, v string) { parts = append(parts, k+"="+url.QueryEscape(v)) }

	add("limit", strconv.Itoa(limit))
	add("offset", strconv.Itoa(offset))
	if f.SortBy != "" {
		add("sort_by", f.SortBy)
	}
	if f.SortOrder != "" {
		add("sort_order", f.SortOrder)
	}
	if len(f.Tags) > 0 {
		for _, t := range f.Tags {
			add("tags[]", t)
		}
	} else if f.Tag != "" {
		add("tag", f.Tag)
	}
	if f.LibraryState != "" {
		add("library_state", f.LibraryState)
	}
	// FieldFilters + PerUserFilters travel together in the UI's `filters`
	// JSON param; the handler splits them after Unmarshal. Combine here so
	// the cache key matches.
	combined := append([]audiobookspkg.FieldFilter{}, f.FieldFilters...)
	combined = append(combined, f.PerUserFilters...)
	if len(combined) > 0 {
		if b, err := json.Marshal(combined); err == nil {
			add("filters", string(b))
		}
	}
	if f.FingerprintStatus != "" {
		add("fingerprint_status", f.FingerprintStatus)
	}
	if f.CoveragePercentMin != nil {
		add("coverage_percent_min", strconv.Itoa(*f.CoveragePercentMin))
	}
	if f.CoveragePercentMax != nil {
		add("coverage_percent_max", strconv.Itoa(*f.CoveragePercentMax))
	}
	// UI always sets is_primary_version=true last; we only set it when the
	// caller asked for primary-only (the UI's default).
	if f.IsPrimaryVersion != nil && *f.IsPrimaryVersion {
		add("is_primary_version", "true")
	}
	var out strings.Builder
	for i, p := range parts {
		if i > 0 {
			out.WriteString("&")
		}
		out.WriteString(p)
	}
	return out.String()
}

func typeName(v any) string { return fmt.Sprintf("%T", v) }

// qry is one cache-warming target. Hoisted to package scope so both the
// eager phase (warmAudiobookListCache) and the background trickle
// (runTrickleWarmer) can pass them around.
type qry struct {
	name    string
	limit   int
	offset  int
	filters audiobookspkg.ListFilters
}

// memReadyChecker is satisfied by *database.PebbleStore. Decoupled
// behind an interface so tests can stub it.
type memReadyChecker interface {
	IsMemReady() bool
}

// resolveDefaultUserID returns a UserID to warm per-user filtered
// queries against (read_status, progress_pct, ...). Prefers "admin",
// falls back to the first user in ListUsers. Returns "" if nothing
// is available — caller should skip per-user warm-up in that case.
func (s *Server) resolveDefaultUserID() string {
	store := s.Ops()
	if store == nil {
		return ""
	}
	if u, err := store.GetUserByUsername("admin"); err == nil && u != nil {
		return u.ID
	}
	users, err := store.ListUsers()
	if err != nil {
		return ""
	}
	// The list is core's, _system and disabled accounts included; nobody browses
	// as either.
	for _, u := range users {
		if u.Status == "active" {
			return u.ID
		}
	}
	return ""
}

// memdbWarmupWaiter is satisfied by *database.PebbleStore.
type memdbWarmupWaiter interface {
	WaitForWarmupCtx(ctx context.Context) error
}

// memdbWarmupWaitBound caps waitForMemdbWarmup. Memdb warmup on a 50K-book DB
// typically takes ~2.5 min, so 5 min is comfortable headroom.
const memdbWarmupWaitBound = 5 * time.Minute

var warmupWaitLog = logger.New("server.warmup-wait")

// waitForMemdbWarmup blocks until the store's async memdb warmup goroutine has
// finished, so a startup warmer reads through memdb instead of running a Pebble
// full scan against a store that is about to answer the same question from RAM.
// It reports whether the caller should go on and warm.
//
// A nil wait (warmup finished) means there is nothing left to wait for: memdb
// is published, OR the warmup failed and the store fell back to Pebble reads.
// Either way the caller warms as before -- memdb path when published, Pebble
// path when not -- so a failed warmup never skips a warm. A store with no
// warmup to wait for (a mock, an in-memory test double) returns true at once.
// Shutdown (bgCtx canceled) returns false: never touch the store again. The
// wait is bounded by memdbWarmupWaitBound; on the bound the caller warms anyway,
// as it did before it waited at all.
func (s *Server) waitForMemdbWarmup(warmer string) bool {
	return s.waitForMemdbWarmupBounded(warmer, memdbWarmupWaitBound)
}

// waitForMemdbWarmupBounded is waitForMemdbWarmup with the bound as a
// parameter, so a test can exercise the bound-hit branch in milliseconds.
func (s *Server) waitForMemdbWarmupBounded(warmer string, bound time.Duration) bool {
	waiter, ok := database.AsCapability[memdbWarmupWaiter](s.Ops())
	if !ok {
		return true
	}
	ctx, cancel := context.WithTimeout(s.bgCtx, bound)
	defer cancel()
	err := waiter.WaitForWarmupCtx(ctx)
	switch {
	case err == nil:
		return true
	case s.bgCtx.Err() != nil:
		return false // server shutting down
	default:
		warmupWaitLog.Warn("%s warm-up: memdb warmup not finished after %s; warming from the Pebble fallback anyway", warmer, bound)
		return true
	}
}

// warmAudiobookListCache waits for memdb to publish, then fires the
// common library-page queries to populate svc.audiobookService.listCache.
// All queries run sequentially against the AudiobookService — no extra
// HTTP overhead.
func (s *Server) warmAudiobookListCache() {
	if s.audiobookService == nil {
		return
	}
	// The Server's store may be wrapped by decorators, so IsMemReady has to be
	// resolved through the chain.
	// AsCapability does that -- this file used to hand-roll the same walk with
	// its own storeUnwrapper type and a bound of 8, half the shared
	// maxUnwrapDepth of 16.
	checker, ok := database.AsCapability[memReadyChecker](s.Ops())
	if !ok {
		// CodeQL go/clear-text-logging (alert #1594): typeName wraps
		// fmt.Sprintf("%T", v), which renders only the dynamic type name
		// (e.g. *database.PebbleStore), never a struct field value — same
		// reasoning as the dismissed #1472/#1595 pair on the s.Ops() logging
		// in server_lifecycle.go. No credential reachable through s.Ops()
		// can appear in this log record. Dismissed via the code-scanning API
		// 2026-08-23.
		slog.Warn("library list warm-up: store doesn't expose IsMemReady, skipping",
			"store_type", typeName(s.Ops()))
		return
	}

	// Wait up to 5 minutes for memdb. Memdb warmup on a 50K-book DB
	// typically takes ~2.5 min, so 5 min is comfortable headroom.
	deadline := time.Now().Add(5 * time.Minute)
	for !checker.IsMemReady() {
		if time.Now().After(deadline) {
			slog.Warn("library list warm-up: memdb not ready after 5 min, skipping")
			return
		}
		select {
		case <-s.bgCtx.Done():
			return // server shutting down — never touch the store again
		case <-time.After(2 * time.Second):
		}
	}

	started := time.Now()
	// Warm-up queries run under bgCtx so Stop()'s bgCancel aborts them
	// before the store closes. context.Background() here let the warmer
	// keep reading the store after Close (panic "pebble: closed").
	ctx := s.bgCtx

	// Each query mirrors what the UI sends on a fresh library-page load.
	// Pagination keys are independent cache entries, so we warm a lot of
	// pages — RAM here means less Pebble cache thrash + zero cold-miss
	// for the user.
	primaryTrue := true
	queries := []qry{}
	// Default UI sort: title asc, primary only — warm the first 20 pages
	// (400 books deep). Covers nearly all browsing without the user
	// hitting a cold cache.
	for off := 0; off < 400; off += 20 {
		queries = append(queries, qry{
			name:    "title-asc-primary",
			limit:   20,
			offset:  off,
			filters: audiobookspkg.ListFilters{IsPrimaryVersion: &primaryTrue, SortBy: "title", SortOrder: "asc"},
		})
	}
	// Title desc — first 5 pages.
	for off := 0; off < 100; off += 20 {
		queries = append(queries, qry{
			name:    "title-desc-primary",
			limit:   20,
			offset:  off,
			filters: audiobookspkg.ListFilters{IsPrimaryVersion: &primaryTrue, SortBy: "title", SortOrder: "desc"},
		})
	}
	// "-review:matched" — books that have NOT yet been matched to metadata.
	// One of the most common filters per user feedback. First 10 pages.
	for off := 0; off < 200; off += 20 {
		queries = append(queries, qry{
			name:   "review-not-matched",
			limit:  20,
			offset: off,
			filters: audiobookspkg.ListFilters{
				IsPrimaryVersion: &primaryTrue,
				SortBy:           "title",
				SortOrder:        "asc",
				FieldFilters: []audiobookspkg.FieldFilter{
					{Field: "review", Value: "matched", Negated: true},
				},
			},
		})
	}
	// "review:matched" inverse (already-matched books).
	for off := 0; off < 100; off += 20 {
		queries = append(queries, qry{
			name:   "review-matched",
			limit:  20,
			offset: off,
			filters: audiobookspkg.ListFilters{
				IsPrimaryVersion: &primaryTrue,
				SortBy:           "title",
				SortOrder:        "asc",
				FieldFilters: []audiobookspkg.FieldFilter{
					{Field: "review", Value: "matched"},
				},
			},
		})
	}
	// library_state filter — organized / imported / suspicious. Common
	// left-rail filter, first 5 pages each.
	for _, state := range []string{"organized", "imported", "suspicious"} {
		for off := 0; off < 100; off += 20 {
			queries = append(queries, qry{
				name:   "library-state-" + state,
				limit:  20,
				offset: off,
				filters: audiobookspkg.ListFilters{
					IsPrimaryVersion: &primaryTrue,
					LibraryState:     state,
					SortBy:           "title",
					SortOrder:        "asc",
				},
			})
		}
	}
	// Tag filters — favorites and read are the popular ones; first 5 pages each.
	for _, tag := range []string{"favorites", "read"} {
		for off := 0; off < 100; off += 20 {
			queries = append(queries, qry{
				name:   "tag-" + tag,
				limit:  20,
				offset: off,
				filters: audiobookspkg.ListFilters{
					IsPrimaryVersion: &primaryTrue,
					Tag:              tag,
					SortBy:           "title",
					SortOrder:        "asc",
				},
			})
		}
	}
	// -tag:read (unread) — first 5 pages.
	for off := 0; off < 100; off += 20 {
		queries = append(queries, qry{
			name:   "not-tag-read",
			limit:  20,
			offset: off,
			filters: audiobookspkg.ListFilters{
				IsPrimaryVersion: &primaryTrue,
				SortBy:           "title",
				SortOrder:        "asc",
				FieldFilters: []audiobookspkg.FieldFilter{
					{Field: "tag", Value: "read", Negated: true},
				},
			},
		})
	}
	// FieldFilter-style binary toggles: yes/no for has_cover, has_written,
	// needs_writeback, has_organized. First 5 pages each.
	binaryFields := []string{"has_cover", "has_written", "needs_writeback", "has_organized"}
	for _, field := range binaryFields {
		for _, val := range []string{"yes", "no"} {
			// needs_writeback:no isn't useful — skip to halve count.
			if field == "needs_writeback" && val == "no" {
				continue
			}
			for off := 0; off < 100; off += 20 {
				queries = append(queries, qry{
					name:   field + "-" + val,
					limit:  20,
					offset: off,
					filters: audiobookspkg.ListFilters{
						IsPrimaryVersion: &primaryTrue,
						SortBy:           "title",
						SortOrder:        "asc",
						FieldFilters: []audiobookspkg.FieldFilter{
							{Field: field, Value: val},
						},
					},
				})
			}
		}
	}
	// review:no_match — already covered review:matched + -review:matched
	// above; add the explicit "rejected" path.
	for off := 0; off < 60; off += 20 {
		queries = append(queries, qry{
			name:   "review-no-match",
			limit:  20,
			offset: off,
			filters: audiobookspkg.ListFilters{
				IsPrimaryVersion: &primaryTrue,
				SortBy:           "title",
				SortOrder:        "asc",
				FieldFilters: []audiobookspkg.FieldFilter{
					{Field: "review", Value: "no_match"},
				},
			},
		})
	}
	// language:en — top-of-list locale filter, first 5 pages.
	for off := 0; off < 100; off += 20 {
		queries = append(queries, qry{
			name:   "language-en",
			limit:  20,
			offset: off,
			filters: audiobookspkg.ListFilters{
				IsPrimaryVersion: &primaryTrue,
				SortBy:           "title",
				SortOrder:        "asc",
				FieldFilters: []audiobookspkg.FieldFilter{
					{Field: "language", Value: "en"},
				},
			},
		})
	}
	// NOT author:Unknown — exclude untagged books, first 5 pages.
	for off := 0; off < 100; off += 20 {
		queries = append(queries, qry{
			name:   "not-author-unknown",
			limit:  20,
			offset: off,
			filters: audiobookspkg.ListFilters{
				IsPrimaryVersion: &primaryTrue,
				SortBy:           "title",
				SortOrder:        "asc",
				FieldFilters: []audiobookspkg.FieldFilter{
					{Field: "author", Value: "Unknown", Negated: true},
				},
			},
		})
	}
	// Format filter — m4b, mp3, m4a. First 5 pages each.
	for _, fmt := range []string{"m4b", "mp3", "m4a"} {
		for off := 0; off < 100; off += 20 {
			queries = append(queries, qry{
				name:   "format-" + fmt,
				limit:  20,
				offset: off,
				filters: audiobookspkg.ListFilters{
					IsPrimaryVersion: &primaryTrue,
					SortBy:           "title",
					SortOrder:        "asc",
					FieldFilters: []audiobookspkg.FieldFilter{
						{Field: "format", Value: fmt},
					},
				},
			})
		}
	}
	// Compound triage queries straight from the filter cheatsheet — these
	// are how the user actually finds work to do. First 5 pages each.
	type compound struct {
		name string
		ff   []audiobookspkg.FieldFilter
		ls   string
	}
	compounds := []compound{
		// Fully processed books: review:matched has_written:yes has_organized:yes
		{name: "fully-processed", ff: []audiobookspkg.FieldFilter{
			{Field: "review", Value: "matched"},
			{Field: "has_written", Value: "yes"},
			{Field: "has_organized", Value: "yes"},
		}},
		// Organized but needs metadata + file write
		{name: "organized-needs-metadata-write", ls: "organized", ff: []audiobookspkg.FieldFilter{
			{Field: "review", Value: "matched", Negated: true},
			{Field: "has_written", Value: "yes", Negated: true},
		}},
		// Metadata applied but not written to files
		{name: "matched-not-written", ff: []audiobookspkg.FieldFilter{
			{Field: "review", Value: "matched"},
			{Field: "has_written", Value: "yes", Negated: true},
		}},
		// Written but not organized
		{name: "written-not-organized", ff: []audiobookspkg.FieldFilter{
			{Field: "review", Value: "matched"},
			{Field: "has_written", Value: "yes"},
			{Field: "has_organized", Value: "yes", Negated: true},
		}},
		// Matched but missing cover art
		{name: "matched-no-cover", ff: []audiobookspkg.FieldFilter{
			{Field: "review", Value: "matched"},
			{Field: "has_cover", Value: "no"},
		}},
		// Imported books needing metadata
		{name: "imported-needs-metadata", ls: "imported", ff: []audiobookspkg.FieldFilter{
			{Field: "review", Value: "matched", Negated: true},
		}},
	}
	for _, c := range compounds {
		for off := 0; off < 100; off += 20 {
			queries = append(queries, qry{
				name:   c.name,
				limit:  20,
				offset: off,
				filters: audiobookspkg.ListFilters{
					IsPrimaryVersion: &primaryTrue,
					LibraryState:     c.ls,
					SortBy:           "title",
					SortOrder:        "asc",
					FieldFilters:     c.ff,
				},
			})
		}
	}
	// Per-user state filters (read_status / progress_pct). These require
	// a UserID — only fire if we can resolve a default admin user.
	// Without UserID the per-user filter is silently skipped and the
	// warm-up entry would be a duplicate of an existing one.
	if adminID := s.resolveDefaultUserID(); adminID != "" {
		perUserGroups := []struct {
			name string
			pu   []audiobookspkg.FieldFilter
		}{
			{name: "read-finished", pu: []audiobookspkg.FieldFilter{{Field: "read_status", Value: "finished"}}},
			{name: "read-in-progress", pu: []audiobookspkg.FieldFilter{{Field: "read_status", Value: "in_progress"}}},
			{name: "read-not-finished", pu: []audiobookspkg.FieldFilter{{Field: "read_status", Value: "finished", Negated: true}}},
			{name: "progress-gt-75", pu: []audiobookspkg.FieldFilter{{Field: "progress_pct", Value: ">75"}}},
		}
		for _, g := range perUserGroups {
			for off := 0; off < 60; off += 20 {
				queries = append(queries, qry{
					name:   g.name,
					limit:  20,
					offset: off,
					filters: audiobookspkg.ListFilters{
						IsPrimaryVersion: &primaryTrue,
						SortBy:           "title",
						SortOrder:        "asc",
						PerUserFilters:   g.pu,
						UserID:           adminID,
					},
				})
			}
		}
	}
	// Plain list, no filter — sidebar/import flow first page.
	queries = append(queries, qry{name: "plain-page-1", limit: 20, offset: 0})
	queries = append(queries, qry{
		name:    "primary-no-sort",
		limit:   20,
		offset:  0,
		filters: audiobookspkg.ListFilters{IsPrimaryVersion: &primaryTrue},
	})

	// Split the backlog into EAGER (run immediately, sequential, small) and
	// TRICKLE (run one-per-tick in background, paced, guarded by the live
	// heap). Eager covers the default UI load so the first "All Books" click
	// after restart is instant. Trickle fills in everything else over ~30 min
	// so peak memory never trampolines.
	eagerQueries := make([]qry, 0, 2)
	trickleQueries := make([]qry, 0, len(queries))
	for _, q := range queries {
		if q.name == "title-asc-primary" && q.offset < 40 {
			eagerQueries = append(eagerQueries, q)
		} else {
			trickleQueries = append(trickleQueries, q)
		}
	}

	slog.Info("library list warm-up backlog split",
		"eager_queries", len(eagerQueries),
		"trickle_queries", len(trickleQueries),
	)
	res, completed := s.runEager(ctx, eagerQueries, defaultHeapGuardEnv())
	if !completed {
		return
	}
	slog.Info("library list warm-up eager complete",
		"queries_warmed", res.hits,
		"cache_entries_populated", res.cached,
		"failures", res.misses,
		"skipped_pressure", res.skipped,
		"duration_ms", time.Since(started).Milliseconds(),
	)

	// Kick off the trickle warmer in its own goroutine so the startup
	// path returns immediately. Trickle owns its own lifetime (runs until
	// the backlog drains or bgCtx is canceled). Enrolled in bgWG — this
	// goroutine runs ~30 min at the default 10s interval and, when it was
	// fire-and-forget, outlived test servers and panicked "pebble: closed"
	// against their closed stores. The Add happens while the parent
	// warmer's own bgWG entry is still held, so it can never race a
	// completed bgWG.Wait in Stop().
	s.bgWG.Go("library-list-trickle-warmer", func() {
		s.runTrickleWarmer(trickleQueries)
	})
}

// eagerResult is what the eager phase did: queries that ran, failed, populated
// a cache entry, and were skipped by the heap guard.
type eagerResult struct {
	hits, misses, cached, skipped int
}

// runEager runs the eager queries sequentially under the heap-pressure guard.
// completed is false only when shutdown aborted it, in which case the caller
// must not go on to the trickle phase.
//
// Guard: the live-heap baseline is sampled ONCE, here, from the GC cycle the
// runtime last completed (no GC is forced for it: every forced cycle re-marks
// the whole ~6GiB memdb heap). The ceiling is heapCeilingMB(baseline, delta,
// limit), the same one the trickle uses. It is checked before EVERY query,
// including the first. If concurrent work (chromem hydrate, etc.) has grown the
// retained heap past the ceiling, the rest of the phase is skipped rather than
// piled on.
//
// The check before the first query used to be a separate pre-flight comparing a
// second read of the same GC cycle's value against baseline+delta, which cannot
// trip, so it only looked like protection. It is meaningful now because the
// ceiling is clamped to the memory-limit cap: when the settled heap already
// sits above that cap (ceiling below baseline), the eager phase is skipped
// before it allocates anything. When no GC has completed yet there is no
// baseline and the guard does not apply.
func (s *Server) runEager(ctx context.Context, eagerQueries []qry, env heapGuardEnv) (res eagerResult, completed bool) {
	baselineMB, baselineOK := env.liveHeapMB()
	ceilingMB := env.ceilingMB(baselineMB)
	slog.Info("library list warm-up eager starting",
		"eager_queries", len(eagerQueries),
		"eager_baseline_mb", baselineMB,
		"eager_baseline_known", baselineOK,
		"eager_delta_mb", env.deltaMB,
		"mem_limit_bytes", env.memLimitBytes(),
		"eager_ceiling_mb", ceilingMB,
	)
	for i, q := range eagerQueries {
		// Abort between queries once shutdown begins -- the store is about
		// to close and any further read panics "pebble: closed".
		if ctx.Err() != nil {
			slog.Info("library list warm-up eager: aborting, server shutting down",
				"completed", i, "remaining", len(eagerQueries)-i)
			return res, false
		}
		if heap, ok := env.liveHeapMB(); baselineOK && heapOverCeiling(heap, ok, ceilingMB) {
			res.skipped = len(eagerQueries) - i
			slog.Warn("library list warm-up eager: heap above ceiling, skipping remaining eager queries",
				"heap_mb", heap, "ceiling_mb", ceilingMB,
				"baseline_mb", baselineMB, "completed", i, "skipped", res.skipped)
			break
		}
		qStart := time.Now()
		// Snapshot the key BEFORE the query, as the trickle phase does: a
		// book write that lands mid-query bumps the generation, and a key
		// taken afterwards would publish this already-stale response under
		// the new generation as if it were fresh.
		raw := buildListCacheRawQuery(q.limit, q.offset, q.filters)
		cacheKey := s.libraryGeneration().Key("list:", audiobookshandler.ListCacheRaw(audience.Everything, raw))
		resp, err := s.buildAudiobookListResponse(ctx, q.limit, q.offset, "", nil, nil, q.filters, false)
		if err != nil {
			res.misses++
			slog.Warn("library list warm-up eager query failed",
				"name", q.name, "offset", q.offset, "err", err)
			continue
		}
		res.hits++
		if len(q.filters.PerUserFilters) == 0 {
			s.listCache.Set(cacheKey, resp)
			res.cached++
		}
		slog.Debug("library list warm-up query ok",
			"name", q.name, "offset", q.offset,
			"duration_ms", time.Since(qStart).Milliseconds())
	}
	return res, true
}

// heapGuardEnv is what both warmer guards (eager and trickle) take from outside
// themselves: the width of their live-heap ceiling, where they read the live
// heap from, and where they read the process memory limit from. Production
// fills it from config and the runtime (defaultHeapGuardEnv); the tests script
// all three so the guards run without touching the runtime's GC state or
// GOMEMLIMIT.
type heapGuardEnv struct {
	deltaMB       uint64
	liveHeapMB    func() (mb uint64, ok bool)
	memLimitBytes func() int64
}

func defaultHeapGuardEnv() heapGuardEnv {
	return heapGuardEnv{
		deltaMB:       warmerMemoryDeltaMB(),
		liveHeapMB:    readLiveHeapMB,
		memLimitBytes: currentMemoryLimitBytes,
	}
}

// ceilingMB is heapCeilingMB for this env's delta and memory limit.
func (e heapGuardEnv) ceilingMB(baselineMB uint64) uint64 {
	return heapCeilingMB(baselineMB, e.deltaMB, e.memLimitBytes())
}

// trickleEnv is heapGuardEnv plus the trickle loop's pacing. The tests fill the
// interval with a millisecond so the loop runs in milliseconds.
type trickleEnv struct {
	heapGuardEnv
	interval time.Duration
}

func defaultTrickleEnv() trickleEnv {
	return trickleEnv{
		heapGuardEnv: defaultHeapGuardEnv(),
		interval:     warmerTrickleInterval(),
	}
}

// runTrickleWarmer pops one query per tick from the backlog, runs it and
// caches the result. It never forces a GC between queries: the runtime paces
// collection, GOMEMLIMIT is the safety net, and every forced cycle re-marks
// the whole memdb heap (~6GiB, ~60M objects), which kept the process at 3.5-4
// cores for the ~30 minutes the trickle ran. Memory guard: if the live heap
// (the last GC cycle's marked bytes) exceeds the baseline by more than
// ListWarmerHeapDeltaMB, or exceeds warmerMemLimitCapPercent of the memory
// limit (heapCeilingMB), at tick start, skip and back off. Already-cached
// entries are skipped (the user may have beat us to it). Total time at default
// 10s interval is ~30 min for ~180 queries.
//
// Only started from warmAudiobookListCache, after it saw memdb published; the
// baseline below relies on that.
func (s *Server) runTrickleWarmer(backlog []qry) {
	s.runTrickle(backlog, defaultTrickleEnv())
}

func (s *Server) runTrickle(backlog []qry, env trickleEnv) {
	if len(backlog) == 0 {
		return
	}
	interval := env.interval
	deltaMB := env.deltaMB
	// Establish the baseline RIGHT NOW, once memdb is published: this is the
	// ONE collection the trickle warmer forces, so the live-heap reading below
	// describes the settled heap rather than whatever cycle happened to finish
	// last during the memdb load (a baseline taken mid-load is stale-low and
	// the ceiling would then skip every remaining query). Anything above
	// baseline+delta means retained memory has grown; back off. Below means
	// there is headroom -- proceed. This adapts to the process's actual
	// steady-state heap (memdb + caches) instead of an absolute ceiling we
	// have to guess at deploy time.
	runtime.GC()
	baselineMB, baselineOK := env.liveHeapMB()
	ceilingMB := env.ceilingMB(baselineMB)
	// Trickle queries run under bgCtx so Stop()'s bgCancel aborts the
	// warmer before the store closes. This loop runs ~30 min at the
	// default 10s interval; with context.Background() it outlived test
	// servers and panicked "pebble: closed" against their closed stores.
	ctx := s.bgCtx
	started := time.Now()
	// F2: re-sample the baseline every 5 minutes inside the trickle loop
	// to track real live-heap drift from concurrent workloads (dedup,
	// embedding, chromem hydrate release). Median of last 3 samples
	// dampens jitter so one transient spike/drop doesn't move the
	// ceiling. With no baseline yet (the metric read zero) the ring starts
	// empty and the guard stays off until a sample arrives.
	const resampleInterval = 5 * time.Minute
	const ceilingChangeLogThreshold = 0.10 // log if |delta| > 10%
	var baselineSamples []uint64
	if baselineOK {
		baselineSamples = []uint64{baselineMB, baselineMB, baselineMB}
	}
	lastResample := time.Now()
	slog.Info("library list trickle warmer starting",
		"queries", len(backlog),
		"interval_ms", interval.Milliseconds(),
		"baseline_mb", baselineMB,
		"baseline_known", baselineOK,
		"delta_mb", deltaMB,
		"mem_limit_bytes", env.memLimitBytes(),
		"effective_ceiling_mb", ceilingMB,
		"resample_interval_ms", resampleInterval.Milliseconds(),
	)

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var (
		idx       int
		hits      int
		misses    int
		cached    int
		skipped   int
		resampled int
		backoff   time.Duration
	)
	for idx < len(backlog) {
		select {
		case <-ctx.Done():
			slog.Info("library list trickle warmer: aborting, server shutting down",
				"completed", idx, "remaining", len(backlog)-idx)
			return
		case <-ticker.C:
		}
		if backoff > 0 {
			select {
			case <-ctx.Done():
				slog.Info("library list trickle warmer: aborting during backoff, server shutting down",
					"completed", idx, "remaining", len(backlog)-idx)
				return
			case <-time.After(backoff):
			}
		}

		// F2: periodically re-sample baseline + recompute ceiling. An unusable
		// reading (no GC cycle completed yet) leaves the baseline and ceiling
		// exactly as they were.
		if time.Since(lastResample) >= resampleInterval {
			lastResample = time.Now()
			if newSample, ok := env.liveHeapMB(); ok {
				// shift ring buffer (oldest out, newest in)
				baselineSamples = append(baselineSamples, newSample)
				if len(baselineSamples) > 3 {
					baselineSamples = baselineSamples[len(baselineSamples)-3:]
				}
				newBaseline := medianUint64(baselineSamples)
				newCeiling := env.ceilingMB(newBaseline)
				oldCeiling := ceilingMB
				oldBaseline := baselineMB
				changeRatio := 0.0
				if oldCeiling > 0 {
					diff := float64(newCeiling) - float64(oldCeiling)
					if diff < 0 {
						diff = -diff
					}
					changeRatio = diff / float64(oldCeiling)
				}
				baselineMB = newBaseline
				ceilingMB = newCeiling
				baselineOK = true
				resampled++
				if changeRatio > ceilingChangeLogThreshold {
					slog.Info("library list trickle warmer ceiling resampled",
						"old_baseline_mb", oldBaseline,
						"new_baseline_mb", newBaseline,
						"old_ceiling_mb", oldCeiling,
						"new_ceiling_mb", newCeiling,
						"sample_mb", newSample,
						"change_pct", int(changeRatio*100),
					)
				} else {
					slog.Debug("library list trickle warmer ceiling resampled (small change)",
						"old_ceiling_mb", oldCeiling,
						"new_ceiling_mb", newCeiling,
						"sample_mb", newSample,
					)
				}
			}
		}

		// Memory-pressure guard: skip this tick if the live heap is above
		// min(baseline+delta, the memory-limit cap). Double the backoff (capped 60s); reset on
		// successful tick. Live heap (what the last GC cycle marked), not RSS
		// or the allocation counter -- we care about retained objects, not
		// garbage awaiting collection or memory already returned to the OS.
		// An unusable reading never trips it, and neither does the lack of a
		// baseline to compare against.
		if heap, ok := env.liveHeapMB(); baselineOK && heapOverCeiling(heap, ok, ceilingMB) {
			skipped++
			if backoff == 0 {
				backoff = interval
			} else if backoff < 60*time.Second {
				backoff *= 2
			}
			slog.Warn("library list trickle warmer: heap above ceiling, backing off",
				"heap_mb", heap, "ceiling_mb", ceilingMB, "baseline_mb", baselineMB,
				"backoff_ms", backoff.Milliseconds())
			continue
		}
		backoff = 0

		q := backlog[idx]
		idx++

		// Skip if already cached (user query or earlier warmer round beat us).
		//
		// The key MUST be generation-scoped like the request path's, or this
		// branch reads the pre-mutation entry, concludes the query is already
		// warm, and skips it forever: the warmer would then be structurally
		// incapable of replacing a stale entry, which is one of the three
		// reasons the phantom-book bug never self-healed.
		//
		// Snapshot the key here and reuse it for the Set below rather than
		// recomputing after the query. If a book mutation lands mid-query the
		// response we just built is already stale, and the old key parks it
		// somewhere no reader can reach — whereas recomputing would publish it
		// under the new generation as if it were fresh.
		raw := buildListCacheRawQuery(q.limit, q.offset, q.filters)
		cacheKey := s.libraryGeneration().Key("list:", audiobookshandler.ListCacheRaw(audience.Everything, raw))
		if len(q.filters.PerUserFilters) == 0 {
			if _, ok := s.listCache.Get(cacheKey); ok {
				continue
			}
		}

		qStart := time.Now()
		resp, err := s.buildAudiobookListResponse(ctx, q.limit, q.offset, "", nil, nil, q.filters, false)
		if err != nil {
			misses++
			slog.Warn("library list trickle warmer query failed",
				"name", q.name, "offset", q.offset, "err", err)
		} else {
			hits++
			if len(q.filters.PerUserFilters) == 0 {
				s.listCache.Set(cacheKey, resp)
				cached++
			}
			slog.Debug("library list trickle warmer query ok",
				"name", q.name, "offset", q.offset,
				"duration_ms", time.Since(qStart).Milliseconds(),
				"progress", fmt.Sprintf("%d/%d", idx, len(backlog)),
			)
		}
	}

	slog.Info("library list trickle warmer complete",
		"queries_warmed", hits,
		"cache_entries_populated", cached,
		"failures", misses,
		"skipped_pressure", skipped,
		"baseline_resamples", resampled,
		"final_baseline_mb", baselineMB,
		"final_ceiling_mb", ceilingMB,
		"duration_ms", time.Since(started).Milliseconds(),
	)
}

// medianUint64 returns the median of a small slice of uint64 values
// (used for the trickle warmer's 3-sample baseline ring buffer).
// Operates on a copy so the caller's slice is not reordered.
func medianUint64(in []uint64) uint64 {
	n := len(in)
	if n == 0 {
		return 0
	}
	cp := make([]uint64, n)
	copy(cp, in)
	// Tiny n (3) — insertion sort is fine and avoids importing sort.
	for i := 1; i < n; i++ {
		for j := i; j > 0 && cp[j-1] > cp[j]; j-- {
			cp[j-1], cp[j] = cp[j], cp[j-1]
		}
	}
	if n%2 == 1 {
		return cp[n/2]
	}
	return (cp[n/2-1] + cp[n/2]) / 2
}

// warmMetadataReviewSnapshot waits for memdb (the review snapshot's batch file
// reads are index lookups only once it is published; it skips the warm
// entirely if memdb never publishes), then builds the
// metadata review page's snapshot, so the first visit after a restart is
// served from it instead of waiting for a whole-cache load (119 s on
// production before the snapshot existed). Runs under bgCtx: shutdown stops it
// and every later background rebuild.
func (s *Server) warmMetadataReviewSnapshot() {
	if s.metadataCacheH == nil {
		return
	}
	// Without memdb the build's batch file reads fall back to a Pebble range
	// per book: tens of thousands of cold reads at startup, competing with
	// everything else starting up. Skip the warm then and let the first review
	// request build -- it pays once, when someone actually wants the page.
	checker, ok := database.AsCapability[memReadyChecker](s.Ops())
	if !ok {
		reviewWarmLog.Info("metadata review warm-up skipped: store has no memdb readiness signal")
		return
	}
	deadline := time.Now().Add(5 * time.Minute)
	for !checker.IsMemReady() {
		if time.Now().After(deadline) {
			reviewWarmLog.Warn("metadata review warm-up skipped: memdb not ready after 5 min; the first review request will build")
			return
		}
		select {
		case <-s.bgCtx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
	if err := s.metadataCacheH.WarmReviewSnapshot(s.bgCtx); err != nil && s.bgCtx.Err() == nil {
		reviewWarmLog.Warn("metadata review snapshot warm-up failed; the first review request will build it: %v", err)
	}
}

var reviewWarmLog = logger.New("server.review-warmer")
