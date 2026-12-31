// file: internal/maintenance/jobs/backfill_file_hashes_nightly_test.go
// guid: 02278c14-32ba-4272-8730-1975e5d4b293

package jobs_test

import (
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/maintenance/jobs"
)

// The nightly run hashes the files of live books only, main versions first.
func TestBackfillFileHashes_LiveBooksScopeAndOrder(t *testing.T) {
	root := hbLibrary(t)
	yes, no, into := true, false, "main"
	row := func(book string) database.BookFileCore {
		return database.BookFileCore{ID: "f-" + book, BookID: book, FilePath: hbWrite(t, root, book+".m4b", book)}
	}
	flagged := row("main")
	flagged.ID, flagged.Missing = "f-flagged", true
	h := newHBStore(t, row("hidden"), row("trashed"), row("merged"), row("no-book"), flagged, row("main"), row("unset"))
	m := h.store()
	m.GetAllBooksCoreFunc = func(limit, offset int) ([]database.BookCore, error) {
		if offset > 0 {
			return nil, nil
		}
		return []database.BookCore{
			{ID: "hidden", IsPrimaryVersion: &no},
			{ID: "trashed", IsPrimaryVersion: &yes, MarkedForDeletion: &yes},
			{ID: "merged", IsPrimaryVersion: &yes, MergedIntoBookID: &into},
			{ID: "main", IsPrimaryVersion: &yes},
			{ID: "unset"},
		}, nil
	}

	_, c, report := runHB(t, m, hbRun{params: `{"live_books":true}`, opID: "01NIGHTLYSCOPE"})

	assert.Equal(t, hbCounts{"hashed": 3}, c)
	assert.ElementsMatch(t, []string{"f-main", "f-unset", "f-hidden"}, h.hashed())
	var order []string
	for _, r := range hbReadReport(t, report) {
		order = append(order, r.fileID)
	}
	assert.Equal(t, []string{"f-main", "f-unset", "f-hidden"}, order, "main versions come before hidden ones")
}

// At stop_at the run ends as a success with what it hashed stored; the next run
// does the rest.
func TestBackfillFileHashes_StopAtStoresAndLeavesTheRest(t *testing.T) {
	root := hbLibrary(t)
	const extra = 40
	var files []database.BookFileCore
	for i := range jobs.HashBackfillChunkSize + extra {
		name := fmt.Sprintf("f%04d", i)
		files = append(files, database.BookFileCore{ID: name, BookID: "b", FilePath: hbWrite(t, root, name+".m4b", name)})
	}
	h := newHBStore(t, files...)

	stop := time.Date(2026, 12, 31, 4, 0, 0, 0, time.UTC)
	var past atomic.Bool
	restoreClock := jobs.SetHashBackfillClock(func() time.Time {
		if past.Load() {
			return stop
		}
		return stop.Add(-time.Minute)
	})
	defer restoreClock()
	restoreHook := jobs.SetHashBackfillCommitHook(func(string, int) error { past.Store(true); return nil })
	defer restoreHook()

	params := `{"live_books":false,"stop_at":"` + stop.Format(time.RFC3339) + `"}`
	rep, err := hbRunJob(t, h.store(), hbRun{params: params, opID: "01NIGHTLYSTOP1"})
	require.NoError(t, err, "reaching the stop time is no failure")
	_ = rep
	assert.Len(t, h.hashed(), jobs.HashBackfillChunkSize, "the finished chunk is stored")

	past.Store(false)
	_, c, _ := runHB(t, h.store(), hbRun{opID: "01NIGHTLYSTOP2"})
	assert.Equal(t, extra, c["hashed"], "the next night takes only what is left")
	assert.Len(t, h.hashed(), len(files))
}

// A run that starts after its stop time (a restart at the window's end) does nothing.
func TestBackfillFileHashes_StopAtInThePast(t *testing.T) {
	root := hbLibrary(t)
	h := newHBStore(t, database.BookFileCore{ID: "f1", BookID: "b1", FilePath: hbWrite(t, root, "a.m4b", "a")})
	_, err := hbRunJob(t, h.store(), hbRun{params: `{"stop_at":"2020-01-01T04:00:00Z"}`, opID: "01NIGHTLYLATE"})
	require.NoError(t, err)
	assert.Empty(t, h.hashed())
}
