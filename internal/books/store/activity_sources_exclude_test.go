// file: internal/books/store/activity_sources_exclude_test.go
// guid: 3c6f1d92-8a47-4e05-b9d1-7f20a5e84c13

package store

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// GetDistinctSources counts what the filtered list would show: an entry
// ActivityFilter.ExcludeEntry hides is not counted, and a source whose only
// entries are hidden is absent. The result is memoized per filter, and a
// predicate cannot be part of the cache key, so a filtered call must neither be
// served from nor stored in the cache - otherwise an unfiltered caller's counts
// leak to a restricted one (or the reverse).
func TestGetDistinctSources_HonoursExcludeEntry(t *testing.T) {
	s := newTestPebbleActivityStore(t)
	base := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	rows := []ActivityEntry{
		{Source: "scanner", Summary: "scan 1", OperationID: "op-shown"},
		{Source: "scanner", Summary: "scan 2", OperationID: "op-hidden"},
		{Source: "scanner", Summary: "scan 3", OperationID: "op-shown"},
		{Source: "repairs", Summary: "plan", OperationID: "op-hidden"},
		{Source: "repairs", Summary: "apply", OperationID: "op-hidden"},
	}
	for i, e := range rows {
		e.Timestamp = base.Add(time.Duration(i) * time.Minute)
		e.Tier, e.Level = "change", "info"
		_, err := s.Record(e)
		require.NoError(t, err)
	}
	ctx := context.Background()
	hide := func(e ActivityEntry) bool { return e.OperationID == "op-hidden" }
	counts := func(f ActivityFilter) map[string]int {
		got, err := s.GetDistinctSources(ctx, f)
		require.NoError(t, err)
		m := map[string]int{}
		for _, sc := range got {
			m[sc.Source] = sc.Count
		}
		return m
	}

	// Unfiltered first, so its result is in the cache when the filtered call runs.
	assert.Equal(t, map[string]int{"scanner": 3, "repairs": 2}, counts(ActivityFilter{}))

	// The hidden entry is not counted; "repairs" has only hidden entries and is absent.
	assert.Equal(t, map[string]int{"scanner": 2}, counts(ActivityFilter{ExcludeEntry: hide}))

	// And the filtered result did not poison the cache for the next caller.
	assert.Equal(t, map[string]int{"scanner": 3, "repairs": 2}, counts(ActivityFilter{}))

	// A predicate that hides nothing changes nothing.
	assert.Equal(t, map[string]int{"scanner": 3, "repairs": 2},
		counts(ActivityFilter{ExcludeEntry: func(ActivityEntry) bool { return false }}))
}

// A predicate that names itself (ExcludeEntryKey) is cached under that name
// only: the same key is served the stored counts without a scan, while the
// unfiltered slot, an unkeyed predicate and another key are not.
func TestGetDistinctSources_CachesAKeyedExcludeEntry(t *testing.T) {
	s := newTestPebbleActivityStore(t)
	base := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	record := func(i int, op string) {
		_, err := s.Record(ActivityEntry{Source: "scanner", Summary: "scan", OperationID: op,
			Timestamp: base.Add(time.Duration(i) * time.Minute), Tier: "change", Level: "info"})
		require.NoError(t, err)
	}
	record(0, "op-shown")
	record(1, "op-hidden")
	ctx := context.Background()
	var asked int
	hide := func(e ActivityEntry) bool { asked++; return e.OperationID == "op-hidden" }
	count := func(f ActivityFilter) int {
		got, err := s.GetDistinctSources(ctx, f)
		require.NoError(t, err)
		n := 0
		for _, sc := range got {
			n += sc.Count
		}
		return n
	}

	assert.Equal(t, 1, count(ActivityFilter{ExcludeEntry: hide, ExcludeEntryKey: "viewer"}))
	require.Positive(t, asked)
	record(2, "op-shown")

	asked = 0
	assert.Equal(t, 1, count(ActivityFilter{ExcludeEntry: hide, ExcludeEntryKey: "viewer"}), "served from the cache")
	assert.Zero(t, asked, "a cached answer judges no row")

	assert.Equal(t, 3, count(ActivityFilter{}), "the unfiltered slot is its own")
	assert.Equal(t, 2, count(ActivityFilter{ExcludeEntry: hide}), "an unkeyed predicate is never cached")
	assert.Equal(t, 2, count(ActivityFilter{ExcludeEntry: hide, ExcludeEntryKey: "admin"}), "another key is its own slot")
}

func TestPactSourcesCacheKey_ExcludeEntryKey(t *testing.T) {
	keep := func(ActivityEntry) bool { return false }
	assert.Equal(t, pactSourcesCacheKey(ActivityFilter{}), pactSourcesCacheKey(ActivityFilter{ExcludeEntryKey: "ignored without a predicate"}))
	assert.NotEqual(t, pactSourcesCacheKey(ActivityFilter{}), pactSourcesCacheKey(ActivityFilter{ExcludeEntry: keep, ExcludeEntryKey: ""}))
	assert.NotEqual(t, pactSourcesCacheKey(ActivityFilter{ExcludeEntry: keep, ExcludeEntryKey: "a"}), pactSourcesCacheKey(ActivityFilter{ExcludeEntry: keep, ExcludeEntryKey: "b"}))
}
