// file: internal/server/file_io_pool_rename_test.go
// version: 1.0.0
// guid: 3c5d7a19-8e24-4b60-a1f7-52c9e0b84d36
// last-edited: 2026-12-04

package server

import (
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
)

// kvRecorder is a pool store that keeps what SetRaw is given.
type kvRecorder struct {
	kvFake
	mu   sync.Mutex
	rows map[string][]byte
}

func (k *kvRecorder) SetRaw(key string, v []byte) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.rows == nil {
		k.rows = map[string][]byte{}
	}
	k.rows[key] = v
	return nil
}

func (k *kvRecorder) get(key string) []byte {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.rows[key]
}

// A job submitted with the entry's rename decision persists it, so the replay
// after a restart (which has no principal) renames for exactly the caller who
// queued the job. A plain Submit persists none: a system job.
func TestFileIOPool_SubmitWithRenamePersistsTheDecision(t *testing.T) {
	for _, tc := range []struct {
		name string
		may  *bool
	}{
		{"withheld", new(false)},
		{"allowed", new(true)},
		{"no decision", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kv := &kvRecorder{}
			pool := NewFileIOPool(1)
			pool.SetStore(kv)
			release := make(chan struct{})
			// Hold the worker so the record is still there to read.
			require.True(t, pool.SubmitTyped("block", "hold", metafetch.Unattended, func() { <-release }))
			t.Cleanup(func() { close(release); pool.Stop() })

			if tc.may == nil {
				require.True(t, pool.Submit("b1", metafetch.Interactive, func() {}))
			} else {
				require.True(t, pool.SubmitWithRename("b1", metafetch.Interactive, *tc.may, func() {}))
			}

			var job FileIOJob
			require.NoError(t, json.Unmarshal(kv.get(pebbleKey("b1", "apply_metadata")), &job))
			if tc.may == nil {
				assert.Nil(t, job.Rename)
				return
			}
			require.NotNil(t, job.Rename)
			assert.Equal(t, *tc.may, *job.Rename)
		})
	}
}

// The restart replay hands the persisted decision to the recovery handler and
// resubmits the job with it, so a second restart replays it the same way.
func TestRecoverInterruptedFileOps_ReplaysThePersistedRenameDecision(t *testing.T) {
	const opType = "test_op_recover_rename"
	t.Cleanup(func() {
		recoveryDispatchMu.Lock()
		delete(recoveryDispatch, opType)
		recoveryDispatchMu.Unlock()
	})
	type seen struct {
		book   string
		rename *bool
	}
	got := make(chan seen, 3)
	RegisterFileOpRecovery(opType, func(book string, _ metafetch.FetchIntent, rename *bool) {
		got <- seen{book, rename}
	})

	rows := []database.KVPair{
		{Key: pendingFileOpPrefix + "alfred:" + opType, Value: []byte(`{"book_id":"alfred","op_type":"` + opType + `","rename":false}`)},
		{Key: pendingFileOpPrefix + "lucius:" + opType, Value: []byte(`{"book_id":"lucius","op_type":"` + opType + `","rename":true}`)},
		{Key: pendingFileOpPrefix + "barbara:" + opType, Value: []byte(`{"book_id":"barbara","op_type":"` + opType + `"}`)},
	}
	kv := &kvRecorder{kvFake: kvFake{rows: rows}}
	pool := NewFileIOPool(1)
	pool.SetStore(kv)
	RecoverInterruptedFileOps(pool, nil)
	pool.Stop()

	byBook := map[string]*bool{}
	for range 3 {
		select {
		case s := <-got:
			byBook[s.book] = s.rename
		case <-time.After(5 * time.Second):
			t.Fatal("a replayed job never ran")
		}
	}
	require.NotNil(t, byBook["alfred"])
	assert.False(t, *byBook["alfred"], "a decision to withhold the rename replays as withheld")
	require.NotNil(t, byBook["lucius"])
	assert.True(t, *byBook["lucius"])
	assert.Nil(t, byBook["barbara"], "a record with no decision replays as a system job")

	// The resubmitted jobs carry the decision forward.
	var job FileIOJob
	require.NoError(t, json.Unmarshal(kv.get(pebbleKey("alfred", opType)), &job))
	require.NotNil(t, job.Rename)
	assert.False(t, *job.Rename)
	var plain FileIOJob
	require.NoError(t, json.Unmarshal(kv.get(pebbleKey("barbara", opType)), &plain))
	assert.Nil(t, plain.Rename)
}

// recoverApplyMetadataFileOp puts the persisted decision on the context the file
// work runs under, which is where metafetch.RenameFor reads it.
func TestRecoverApplyMetadataFileOp_CarriesTheRenameDecision(t *testing.T) {
	for _, tc := range []struct {
		name        string
		rename      *bool
		wantDecided bool
		wantAllowed bool
	}{
		{"withheld", new(false), true, false},
		{"allowed", new(true), true, true},
		{"none", nil, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeApplyRecoverer{}
			recoverApplyMetadataFileOp(f, "b1", metafetch.Interactive, tc.rename)
			require.Len(t, f.ctxs, 1)
			allowed, decided := metafetch.RenameDecision(f.ctxs[0])
			assert.Equal(t, tc.wantDecided, decided)
			assert.Equal(t, tc.wantAllowed, allowed)
		})
	}
}
