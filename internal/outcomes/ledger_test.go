// file: internal/outcomes/ledger_test.go
// version: 1.0.0
// guid: 9a4e1c72-3b85-4d60-8f2a-6e0b7c3d5a18
// last-edited: 2026-11-29

package outcomes

import (
	"bytes"
	"context"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// memBackend is an in-memory Backend.
type memBackend struct {
	mu sync.Mutex
	m  map[string][]byte
}

func newMem() *memBackend { return &memBackend{m: map[string][]byte{}} }

func (b *memBackend) Apply(puts []KV, dels [][]byte) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, p := range puts {
		b.m[string(p.Key)] = append([]byte(nil), p.Value...)
	}
	for _, k := range dels {
		delete(b.m, string(k))
	}
	return nil
}
func (b *memBackend) Get(k []byte) ([]byte, bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	v, ok := b.m[string(k)]
	return v, ok, nil
}
func (b *memBackend) Scan(prefix []byte, fn func(k, v []byte) bool) error {
	b.mu.Lock()
	keys := make([]string, 0)
	for k := range b.m {
		if bytes.HasPrefix([]byte(k), prefix) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	type kv struct{ k, v []byte }
	rows := make([]kv, 0, len(keys))
	for _, k := range keys {
		rows = append(rows, kv{[]byte(k), b.m[k]})
	}
	b.mu.Unlock()
	for _, r := range rows {
		if !fn(r.k, r.v) {
			break
		}
	}
	return nil
}

func TestRecord_RejectsUnknownStageAndEmptyBook(t *testing.T) {
	l := New(newMem())
	assert.Error(t, l.Record(context.Background(), Entry{BookID: "", Stage: StageTagWrite, Result: ResultFailed}))
	assert.Error(t, l.Record(context.Background(), Entry{BookID: "b", Stage: "bogus", Result: ResultFailed}))
	assert.Error(t, l.Record(context.Background(), Entry{BookID: "b", Stage: StageTagWrite, Result: "maybe"}))
}

func TestRecord_FailureThenSuccessClearsCurrentFailureKeepsHistory(t *testing.T) {
	l := New(newMem())
	ctx := context.Background()
	require.NoError(t, l.Record(ctx, Entry{BookID: "batman-1", Stage: StageTagWrite, Result: ResultFailed, Reason: ReasonWriteError, Detail: "Gotham.m4b: disk full", OpID: "op-1"}))

	failed, err := l.FailedBooks(StageTagWrite)
	require.NoError(t, err)
	assert.Equal(t, map[string]Reason{"batman-1": ReasonWriteError}, failed)

	require.NoError(t, l.Record(ctx, Entry{BookID: "batman-1", Stage: StageTagWrite, Result: ResultOK}))
	failed, err = l.FailedBooks(StageTagWrite)
	require.NoError(t, err)
	assert.Empty(t, failed, "a later success ends the current failure")

	hist, err := l.Failures("batman-1", StageTagWrite, 0)
	require.NoError(t, err)
	require.Len(t, hist, 1, "the failure stays in the history")
	assert.Equal(t, "op-1", hist[0].OpID)

	last, err := l.Last("batman-1")
	require.NoError(t, err)
	assert.Equal(t, ResultOK, last[StageTagWrite].Result)
	assert.Equal(t, ReasonOK, last[StageTagWrite].Reason)
}

func TestRecord_StagesAreIndependent(t *testing.T) {
	l := New(newMem())
	ctx := context.Background()
	require.NoError(t, l.Record(ctx, Entry{BookID: "robin", Stage: StageTagWrite, Result: ResultFailed, Reason: ReasonWriteError}))
	require.NoError(t, l.Record(ctx, Entry{BookID: "robin", Stage: StageCoverEmbed, Result: ResultOK}))
	f, _ := l.FailedBooks(StageTagWrite)
	assert.Contains(t, f, "robin", "an ok at another stage does not clear the tag-write failure")
}

func TestRecord_BoundsFailuresPerBookAndStage(t *testing.T) {
	mem := newMem()
	l := New(mem)
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < MaxFailuresPerStage+7; i++ {
		require.NoError(t, l.Record(context.Background(), Entry{
			BookID: "joker", Stage: StageRename, Result: ResultFailed, Reason: ReasonRenameError,
			At: base.Add(time.Duration(i) * time.Minute), Detail: strings.Repeat("x", 1) + string(rune('a'+i%26)),
		}))
	}
	hist, err := l.Failures("joker", StageRename, 1000)
	require.NoError(t, err)
	assert.Len(t, hist, MaxFailuresPerStage)
	assert.True(t, hist[0].At.After(hist[len(hist)-1].At), "newest first")
	assert.Equal(t, base.Add(time.Duration(MaxFailuresPerStage+6)*time.Minute), hist[0].At, "the newest survives")
}

func TestRecord_ReasonAndDetailAreBounded(t *testing.T) {
	l := New(newMem())
	require.NoError(t, l.Record(context.Background(), Entry{BookID: "alfred", Stage: StageCandidateApply, Result: ResultFailed,
		Reason: "Has Spaces And /paths", Detail: strings.Repeat("é", 500)}))
	h, err := l.Failures("alfred", "", 0)
	require.NoError(t, err)
	require.Len(t, h, 1)
	assert.Equal(t, ReasonOther, h[0].Reason)
	assert.LessOrEqual(t, len(h[0].Detail), MaxDetailLen)
	assert.True(t, strings.HasSuffix(h[0].Detail, "é"), "cut on a rune boundary")
}

func TestRecord_GateCodeSurvivesAsReason(t *testing.T) {
	l := New(newMem())
	require.NoError(t, l.Record(context.Background(), Entry{BookID: "gordon", Stage: StageCandidateApply, Result: ResultFailed, Reason: "title_mismatch"}))
	f, _ := l.FailedBooks(StageCandidateApply)
	assert.Equal(t, Reason("title_mismatch"), f["gordon"])
}

func TestRecord_ConcurrentWritersKeepTheBound(t *testing.T) {
	l := New(newMem())
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				_ = l.Record(context.Background(), Entry{BookID: "bane", Stage: StageTagWrite, Result: ResultFailed, Reason: ReasonWriteError})
			}
		}()
	}
	wg.Wait()
	h, err := l.Failures("bane", StageTagWrite, 1000)
	require.NoError(t, err)
	assert.Len(t, h, MaxFailuresPerStage)
}

func TestStageGroups(t *testing.T) {
	assert.Equal(t, GroupSearch, StageGroup(StageMetadataSearch))
	assert.Equal(t, GroupApply, StageGroup(StageCandidateApply))
	for _, s := range []Stage{StageTagWrite, StageCoverEmbed, StageVerifyAfterWrite, StageRename} {
		assert.Equal(t, GroupFiles, StageGroup(s))
	}
	n := 0
	for _, g := range Groups {
		n += len(StagesOf(g))
	}
	assert.Equal(t, len(Stages), n, "every stage is in exactly one group")
}

func TestNoopRecorder(t *testing.T) {
	var r Recorder = Noop{}
	assert.NoError(t, r.Record(context.Background(), Entry{}))
}
