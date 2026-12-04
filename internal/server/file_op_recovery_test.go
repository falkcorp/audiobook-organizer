// file: internal/server/file_op_recovery_test.go
// version: 1.4.1
// guid: 2b8e5d17-4c6a-49f3-a0e1-7d93c5b28f46
// last-edited: 2026-11-18

package server

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
)

// fakeApplyRecoverer counts tag writes the way FinishApplyFileWork performs
// them: at most one per call (its write-once guard is pinned by metafetch's
// TestFinishApplyFileWork_WritesTagsOnce).
type fakeApplyRecoverer struct {
	calls     []string
	tagWrites int
	ctxs      []context.Context
	intents   []metafetch.FetchIntent
}

func (f *fakeApplyRecoverer) FinishApplyFileWork(ctx context.Context, id, cover string, fileIO, writeTags bool, intent metafetch.FetchIntent, _ func() error) error {
	f.ctxs = append(f.ctxs, ctx)
	f.intents = append(f.intents, intent)
	f.calls = append(f.calls, fmt.Sprintf("%s|%s|%v|%v", id, cover, fileIO, writeTags))
	if writeTags {
		f.tagWrites++
	}
	return nil
}

// The replay used to call ApplyMetadataFileIO and then WriteBackMetadataForBook,
// tagging every file twice under auto_write_tags_on_apply.
func TestRecoverApplyMetadataFileOp_WritesTagsOnce(t *testing.T) {
	f := &fakeApplyRecoverer{}
	recoverApplyMetadataFileOp(f, "b1", metafetch.Unattended, nil)

	assert.Equal(t, []string{"b1||true|true"}, f.calls, "one pass through the shared sequel")
	assert.Equal(t, 1, f.tagWrites)

	recoverApplyMetadataFileOp(f, "b2", metafetch.Unattended, nil)
	assert.Equal(t, 2, f.tagWrites)
}

// Auto-fetch's file work is queued on the pool under its own op type, so a
// restart replays it with the auto-fetch rules. The scheduler takes no path
// lock: the file work locks for itself, on the path it writes (pinned by
// metafetch's TestFileWork_AutoFetchAndManualApplySerializeOnLibraryCopyPath).
func TestAutoFetchScheduler_RunsOnPool(t *testing.T) {
	pool := NewFileIOPool(1)
	defer pool.Stop()

	release := make(chan struct{})
	done := make(chan struct{})
	sched := newAutoFetchScheduler(func() *FileIOPool { return pool })
	sched("b1", metafetch.Unattended, func() { <-release; close(done) })

	var opTypes []string
	for _, j := range pool.PendingJobs() {
		opTypes = append(opTypes, j.OpType)
	}
	assert.Equal(t, []string{autoFetchFileOpType}, opTypes, "queued as auto-fetch work so a replay runs the auto-fetch rules")
	close(release)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the queued auto-fetch work never ran")
	}

	// No pool (test servers): the work runs inline.
	ran := false
	newAutoFetchScheduler(func() *FileIOPool { return nil })("b2", metafetch.Unattended, func() { ran = true })
	assert.True(t, ran)
}
