- [ ] **ACTIVITY-SOURCES-FILTERED-UNCACHED** `GET /api/v1/activity/sources` never
      reuses a result for a caller whose reads carry an exclusion, and since
      2026-10-30 every caller's does (`ActivityHandler.ListActivitySources` sets
      `ExcludeEntry` for the Repairs check even with users.manage, and
      `PebbleActivityStore.GetDistinctSources` skips its cache when one is set).
      So each UI poll (about every 90 s) rescans up to `activityQueryScanBudget`
      entries and runs the visibility predicate on each. The user-text check got
      cheaper on 2026-11-30, but the rescan and decode remain. A cache key per
      visibility class (seeAll or not, the Repairs reader's grant) would let
      callers of one class share an answer. Needs a decision on how stale a
      count may be per class, and a cell proving two classes never share one.
