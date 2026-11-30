// file: internal/outcomes/ledger_test.go
// version: 1.0.1
// guid: 9a4e1c72-3b85-4d60-8f2a-6e0b7c3d5a18
// last-edited: 2026-11-29

package outcomes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	h, err := l.Failures("bane", StageTagWrite, 0)
	require.NoError(t, err)
	assert.Len(t, h, 80, "all inside the window: nothing folded, nothing lost")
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

// failN records n failures for the book, one per day ending at end.
func failN(t *testing.T, l *Ledger, book string, st Stage, n int, end time.Time) {
	t.Helper()
	for i := n - 1; i >= 0; i-- {
		require.NoError(t, l.Record(context.Background(), Entry{
			BookID: book, Stage: st, Result: ResultFailed, Reason: ReasonWriteError,
			At: end.Add(-time.Duration(i) * 24 * time.Hour), OpID: fmt.Sprintf("op-%03d", i),
			Detail: fmt.Sprintf("track %d", i%7),
		}))
	}
}

func TestFold_OldRowsMoveToTheArchiveAndNothingIsLost(t *testing.T) {
	l := New(newMem(), WithRetentionFunc(func() Retention { return Retention{Window: 30 * 24 * time.Hour, MinRecent: 5} }))
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	l.now = func() time.Time { return now }
	failN(t, l, "two-face", StageTagWrite, 100, now)

	recent, err := l.Failures("two-face", StageTagWrite, 0)
	require.NoError(t, err)
	archived, err := l.Archived("two-face", StageTagWrite)
	require.NoError(t, err)
	sums, err := l.ArchiveSummaries("two-face")
	require.NoError(t, err)

	assert.Len(t, recent, 31, "the 30-day window (inclusive of today) stays as rows")
	assert.Len(t, archived, 69)
	assert.Equal(t, 100, len(recent)+len(archived), "every entry exists exactly once")
	sum := sums[StageTagWrite]
	assert.Equal(t, 69, sum.Count)
	assert.Equal(t, 69, sum.ByReason[ReasonWriteError])
	assert.True(t, sum.First.Before(sum.Last))
	ids := map[string]bool{}
	for _, e := range append(recent, archived...) {
		assert.False(t, ids[e.OpID], "entry %s is in both forms", e.OpID)
		ids[e.OpID] = true
	}
}

func TestFold_MinRecentKeepsMoreThanTheWindow(t *testing.T) {
	l := New(newMem(), WithRetentionFunc(func() Retention { return Retention{Window: time.Hour, MinRecent: 10} }))
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	l.now = func() time.Time { return now }
	failN(t, l, "scarecrow", StageRename, 25, now)
	recent, _ := l.Failures("scarecrow", StageRename, 0)
	assert.Len(t, recent, 10)
	sums, _ := l.ArchiveSummaries("scarecrow")
	assert.Equal(t, 15, sums[StageRename].Count)
}

// faultBackend fails the Nth Apply WITHOUT applying it, as a crash before the
// batch commit does. Apply is atomic: a failed one leaves the state untouched.
type faultBackend struct {
	*memBackend
	failAt, calls int
}

func (b *faultBackend) Apply(p []KV, d [][]byte) error {
	b.calls++
	if b.calls == b.failAt {
		return errors.New("crash before commit")
	}
	return b.memBackend.Apply(p, d)
}

func TestFold_CrashBeforeCommitLosesNothingAndRetryFolds(t *testing.T) {
	for failAt := 1; failAt <= 40; failAt += 3 {
		fb := &faultBackend{memBackend: newMem(), failAt: failAt}
		l := New(fb, WithRetentionFunc(func() Retention { return Retention{Window: 24 * time.Hour, MinRecent: 2} }))
		now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
		l.now = func() time.Time { return now }
		recorded := 0
		for i := 29; i >= 0; i-- {
			err := l.Record(context.Background(), Entry{BookID: "penguin", Stage: StageTagWrite, Result: ResultFailed,
				Reason: ReasonWriteError, At: now.Add(-time.Duration(i) * 24 * time.Hour), OpID: fmt.Sprintf("op-%d", i)})
			if err == nil {
				recorded++
			}
		}
		recent, err := l.Failures("penguin", StageTagWrite, 0)
		require.NoError(t, err)
		archived, err := l.Archived("penguin", StageTagWrite)
		require.NoError(t, err)
		seen := map[string]int{}
		for _, e := range append(recent, archived...) {
			seen[e.OpID]++
		}
		assert.Len(t, seen, recorded, "failAt=%d: an entry was lost", failAt)
		for id, n := range seen {
			assert.Equal(t, 1, n, "failAt=%d: %s is in both forms", failAt, id)
		}
	}
}

// A backend that applied the archive write but not the deletes (not ours, but
// the fold must still be idempotent against it): the next fold must not double
// the entries already archived.
func TestFold_ReplayIsIdempotent(t *testing.T) {
	mem := newMem()
	l := New(mem, WithRetentionFunc(func() Retention { return Retention{Window: time.Hour, MinRecent: 1} }))
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	l.now = func() time.Time { return now }
	failN(t, l, "riddler", StageCoverEmbed, 6, now)
	before, _ := l.Archived("riddler", StageCoverEmbed)

	// Re-create the folded rows (under their original ids) as if their deletes
	// never landed.
	items, err := l.readArchiveItems("riddler", StageCoverEmbed)
	require.NoError(t, err)
	for _, it := range items {
		var e Entry
		for _, x := range before {
			if x.At.UnixNano() == it.At {
				e = x
			}
		}
		data, _ := jsonMarshal(e)
		require.NoError(t, mem.Apply([]KV{{append(failPrefix("riddler", StageCoverEmbed), it.ID...), data}}, nil))
	}
	require.NoError(t, l.Record(context.Background(), Entry{BookID: "riddler", Stage: StageCoverEmbed, Result: ResultOK}))

	after, err := l.Archived("riddler", StageCoverEmbed)
	require.NoError(t, err)
	seen := map[string]int{}
	for _, e := range after {
		seen[e.OpID]++
	}
	for id, n := range seen {
		assert.Equal(t, 1, n, "%s archived twice", id)
	}
	assert.GreaterOrEqual(t, len(after), len(before))
}

func TestArchive_UnreadableRecordIsNeverOverwritten(t *testing.T) {
	mem := newMem()
	require.NoError(t, mem.Apply([]KV{{archiveKey("ras", StageTagWrite), []byte("garbage")}}, nil))
	l := New(mem, WithRetentionFunc(func() Retention { return Retention{Window: time.Hour, MinRecent: 0} }))
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	l.now = func() time.Time { return now }
	err := l.Record(context.Background(), Entry{BookID: "ras", Stage: StageTagWrite, Result: ResultFailed,
		Reason: ReasonWriteError, At: now.Add(-48 * time.Hour)})
	require.NoError(t, err, "the row is stored; the fold of old rows is what is skipped")
	v, _, _ := mem.Get(archiveKey("ras", StageTagWrite))
	assert.Equal(t, "garbage", string(v))
}

// An unreadable archive with old rows due to fold: the new row is still
// stored, the old rows stay where they are, and the archive is untouched.
func TestArchive_UnreadableArchiveStillStoresTheNewRow(t *testing.T) {
	mem := newMem()
	l := New(mem, WithRetentionFunc(func() Retention { return Retention{Window: time.Hour, MinRecent: 0} }))
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	l.now = func() time.Time { return now }
	require.NoError(t, l.Record(context.Background(), Entry{BookID: "joker", Stage: StageTagWrite, Result: ResultFailed,
		Reason: ReasonWriteError, At: now.Add(-72 * time.Hour), Detail: "old"}))
	require.NoError(t, mem.Apply([]KV{{archiveKey("joker", StageTagWrite), []byte("garbage")}}, nil))

	err := l.Record(context.Background(), Entry{BookID: "joker", Stage: StageTagWrite, Result: ResultFailed,
		Reason: ReasonWriteError, At: now.Add(-time.Minute), Detail: "new"})
	require.NoError(t, err, "a broken archive must not stop the ledger recording")

	rows, err := l.Failures("joker", StageTagWrite, 0)
	require.NoError(t, err)
	var details []string
	for _, r := range rows {
		details = append(details, r.Detail)
	}
	assert.ElementsMatch(t, []string{"new", "old"}, details, "the new row is stored and the old row is not deleted")
	v, _, _ := mem.Get(archiveKey("joker", StageTagWrite))
	assert.Equal(t, "garbage", string(v), "the unreadable archive is never overwritten")
	last, err := l.Last("joker")
	require.NoError(t, err)
	assert.Equal(t, "new", last[StageTagWrite].Detail)
}

// Reports the archive size after a year of daily failures (the nightly job
// retries a persistently failing book every day), with realistic ULID op ids.
func TestArchive_YearSize(t *testing.T) {
	mem := newMem()
	l := New(mem)
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	l.now = func() time.Time { return now }
	const alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	ulid := func(i int) string {
		b := make([]byte, 26)
		x := uint64(i)*2862933555777941757 + 3037000493
		for j := range b {
			x = x*6364136223846793005 + 1442695040888963407
			b[j] = alphabet[(x>>59)&31]
		}
		return string(b)
	}
	for i := 364; i >= 0; i-- {
		require.NoError(t, l.Record(context.Background(), Entry{
			BookID: ulid(1), Stage: StageTagWrite, Result: ResultFailed, Reason: ReasonWriteError,
			At: now.Add(-time.Duration(i) * 24 * time.Hour), OpID: ulid(1000 + i),
			Detail: "tag write failed for track " + fmt.Sprint(i%12) + ": permission denied",
		}))
	}
	v, _, _ := mem.Get(archiveKey(ulid(1), StageTagWrite))
	sums, _ := l.ArchiveSummaries(ulid(1))
	t.Logf("archive after 365 daily failures: %d entries folded, %d bytes (%.1f bytes/entry)", sums[StageTagWrite].Count, len(v), float64(len(v))/float64(sums[StageTagWrite].Count))
	assert.Less(t, len(v), 20*1024, "a persistently failing book stays under 20 KB per stage per year")
}

func jsonMarshal(v any) ([]byte, error) { return json.Marshal(v) }
