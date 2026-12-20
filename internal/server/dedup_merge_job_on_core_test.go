// file: internal/server/dedup_merge_job_on_core_test.go
// guid: 77ccc408-2acb-46f0-add3-98a16be61b6e

package server

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/falkcorp/mediacore/tasks"
)

// The merge run is a valid live-only writer that shares dedup.book-merge's key,
// so it never runs beside a merge or a combine of the same books.
func TestDedupMergeJobNative_IsAValidWriterBesideBookMerge(t *testing.T) {
	d := (&Server{}).dedupMergeJobNative()
	assert.Equal(t, dedupMergeJobKind, d.Kind())
	assert.Empty(t, tasks.Problems(d))
	c := tasks.CommonOf(d)
	assert.False(t, c.Effects.IsReadOnly())
	assert.Equal(t, tasks.CommonOf((&Server{}).bookCombineNative(t7TestDeps(t), nil)).ConcurrencyKey, c.ConcurrencyKey)
	assert.Equal(t, dedupMergeJobOwnerRoute, c.Perms.OwnerRouteOnly)
}

// Without the tasks flip's client there is nothing to start, and the routes
// merge in the request.
func TestDedupMergeJobStarter_NilWithoutTheTaskClient(t *testing.T) {
	assert.Nil(t, (&Server{}).dedupMergeJobStarter())
}
