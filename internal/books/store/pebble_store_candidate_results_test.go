// file: internal/books/store/pebble_store_candidate_results_test.go
// version: 0.1.0
// guid: c41e8b07-93d2-4a5f-86b1-2f7d0e5a9c36
// last-edited: 2026-11-28

package store

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/falkcorp/mediacore/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newCandidateResultStore(t *testing.T) *PebbleStore {
	t.Helper()
	s, err := NewPebbleStoreInMemory("db")
	require.NoError(t, err)
	t.Cleanup(func() { s.Close() })
	return s
}

func batmanRow(run, book, status string) *OperationResult {
	return &OperationResult{
		OperationID: run,
		BookID:      book,
		Status:      status,
		ResultJSON:  fmt.Sprintf(`{"book_id":%q,"status":%q,"title":"Batman: Year One"}`, book, status),
	}
}

// TestCandidateResults_RoundTrip: what PutCandidateResult stores
// GetCandidateResults returns, field for field, and the stored value decodes
// as HEAD's op_result: row does (the same struct, the same JSON keys).
func TestCandidateResults_RoundTrip(t *testing.T) {
	s := newCandidateResultStore(t)
	in := batmanRow("run-gotham", "book-1", "matched")
	require.NoError(t, s.PutCandidateResult(in))

	got, err := s.GetCandidateResults("run-gotham")
	require.NoError(t, err)
	require.Len(t, got, 1)
	// The stored stamp has lost its monotonic reading; Equal compares the instant.
	assert.True(t, in.CreatedAt.Equal(got[0].CreatedAt), "the restamped CreatedAt is what is stored")
	want, have := *in, got[0]
	want.CreatedAt, have.CreatedAt = time.Time{}, time.Time{}
	assert.Equal(t, want, have, "the row read back is the row written")

	raw, closer, err := s.db.Get([]byte("metadata_candidate_result:run-gotham:book-1"))
	require.NoError(t, err)
	defer closer.Close()
	assert.JSONEq(t, string(mustJSON(t, in)), string(raw))
}

// TestCandidateResults_PrefixIsolation: run "a" never reads run "ab"'s rows,
// and a run id holding ':' is refused on both sides, because a:b's rows would
// read as run "a"'s.
func TestCandidateResults_PrefixIsolation(t *testing.T) {
	s := newCandidateResultStore(t)
	require.NoError(t, s.PutCandidateResult(batmanRow("a", "book-1", "matched")))
	require.NoError(t, s.PutCandidateResult(batmanRow("ab", "book-2", "matched")))
	require.NoError(t, s.PutCandidateResult(batmanRow("ab", "book-3", "matched")))

	a, err := s.GetCandidateResults("a")
	require.NoError(t, err)
	require.Len(t, a, 1)
	assert.Equal(t, "book-1", a[0].BookID)
	ab, err := s.GetCandidateResults("ab")
	require.NoError(t, err)
	assert.Len(t, ab, 2)

	assert.Error(t, s.PutCandidateResult(batmanRow("a:b", "book-1", "matched")))
	_, err = s.GetCandidateResults("a:b")
	assert.Error(t, err)
	_, err = s.GetCandidateResults("")
	assert.Error(t, err)
	assert.Error(t, s.PutCandidateResult(nil))
	assert.Error(t, s.PutCandidateResult(batmanRow("", "book-1", "matched")))
	assert.Error(t, s.PutCandidateResult(batmanRow("a", "", "matched")))
}

// TestCandidateResults_RewriteRestampsCreatedAt: a rewrite of a (run, book)
// replaces the row and moves its CreatedAt to the write time, as
// CreateOperationResult does (the latest-result-across-runs readers order by
// it), mutating the argument.
func TestCandidateResults_RewriteRestampsCreatedAt(t *testing.T) {
	s := newCandidateResultStore(t)
	old := batmanRow("run-gotham", "book-1", "matched")
	require.NoError(t, s.PutCandidateResult(old))
	first := old.CreatedAt
	require.False(t, first.IsZero(), "the put must restamp its argument")

	time.Sleep(5 * time.Millisecond)
	next := batmanRow("run-gotham", "book-1", "rejected")
	next.CreatedAt = time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC) // a stale stamp the write must replace
	require.NoError(t, s.PutCandidateResult(next))
	assert.True(t, next.CreatedAt.After(first), "the rewrite is stamped at its own write time, not the stale one it carried")

	got, err := s.GetCandidateResults("run-gotham")
	require.NoError(t, err)
	require.Len(t, got, 1, "a rewrite replaces the row for its (run, book)")
	assert.Equal(t, "rejected", got[0].Status)
	assert.True(t, got[0].CreatedAt.Equal(next.CreatedAt))
}

// TestCandidateResults_OrderMatchesOpResults: the family is read in the order
// GetOperationResults reads op_result: rows (key order, by book id), whatever
// order the rows were written in.
func TestCandidateResults_OrderMatchesOpResults(t *testing.T) {
	s := newCandidateResultStore(t)
	for _, b := range []string{"book-30", "book-02", "book-11", "book-100", "book-2"} {
		require.NoError(t, s.CreateOperationResult(batmanRow("run-gotham", b, "matched")))
		require.NoError(t, s.PutCandidateResult(batmanRow("run-gotham", b, "matched")))
	}
	head, err := s.GetOperationResults("run-gotham")
	require.NoError(t, err)
	got, err := s.GetCandidateResults("run-gotham")
	require.NoError(t, err)
	require.Len(t, head, 5)
	require.Len(t, got, 5)
	var headIDs, gotIDs []string
	for i := range head {
		headIDs = append(headIDs, head[i].BookID)
		gotIDs = append(gotIDs, got[i].BookID)
	}
	assert.Equal(t, headIDs, gotIDs)
	assert.Equal(t, []string{"book-02", "book-100", "book-11", "book-2", "book-30"}, gotIDs, "plain byte order of the book id")
}

// TestCandidateResults_UndecodableRowFailsTheRead: a row that does not decode
// fails the read and names its key. HEAD's GetOperationResults skips it; a
// skipped candidate is one the review list and the apply never see (ruling
// 4b, fail closed). The cell also pins the HEAD behaviour it narrows, so a
// change to either is a visible decision.
func TestCandidateResults_UndecodableRowFailsTheRead(t *testing.T) {
	s := newCandidateResultStore(t)
	require.NoError(t, s.PutCandidateResult(batmanRow("run-gotham", "book-1", "matched")))
	require.NoError(t, s.db.Set([]byte("metadata_candidate_result:run-gotham:book-2"), []byte("{not json"), pebble.Sync))
	require.NoError(t, s.CreateOperationResult(batmanRow("run-gotham", "book-1", "matched")))
	require.NoError(t, s.db.Set([]byte("op_result:run-gotham:book-2"), []byte("{not json"), pebble.Sync))

	_, err := s.GetCandidateResults("run-gotham")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "metadata_candidate_result:run-gotham:book-2")
	assert.ErrorIs(t, err, ErrCandidateRowUndecodable, "a reader chooses its answer by the sentinel, not the text")

	head, err := s.GetOperationResults("run-gotham")
	require.NoError(t, err)
	assert.Len(t, head, 1, "HEAD's reader silently drops the undecodable row")
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return b
}

// TestCandidateResults_PutIsSyncedToDisk: a row PutCandidateResult has returned
// for is on disk. The store opens on a crashable in-memory filesystem, a crash
// image is taken right after the Put (what survives a power cut: only synced
// bytes), and a store reopened on that image holds the row. With the write
// unsynced the image has no row.
func TestCandidateResults_PutIsSyncedToDisk(t *testing.T) {
	mem := vfs.NewCrashableMem()
	s, err := OpenStandalone("db", StandaloneOptions{FS: storage.FSOf(mem)})
	require.NoError(t, err)
	require.NoError(t, s.PutCandidateResult(batmanRow("run-gotham", "book-1", "matched")))
	crashed := mem.CrashClone(vfs.CrashCloneCfg{})
	require.NoError(t, s.Close())

	re, err := OpenStandalone("db", StandaloneOptions{FS: storage.FSOf(crashed)})
	require.NoError(t, err)
	t.Cleanup(func() { re.Close() })
	got, err := re.GetCandidateResults("run-gotham")
	require.NoError(t, err)
	assert.Len(t, got, 1, "the crash image holds the row the Put returned for")
}

// TestCandidateResults_ColonRunIDIsRefusedOnPut: a run id holding ':' cannot be
// written, so no row ever sits at a key that reads as another run's. The
// attempt leaves run "R1" with no rows.
func TestCandidateResults_ColonRunIDIsRefusedOnPut(t *testing.T) {
	s := newCandidateResultStore(t)
	require.Error(t, s.PutCandidateResult(batmanRow("R1:b1", "x", "matched")))
	got, err := s.GetCandidateResults("R1")
	require.NoError(t, err)
	assert.Empty(t, got, "the refused row did not land under run R1")
}

// TestCandidateResults_ColonRunIDIsRefusedOnGet: a read of a run id holding ':'
// errors rather than answering with the rows of the shorter run it spells. The
// row is seeded raw, past the Put-side refusal, so the cell stands on the read
// side alone.
func TestCandidateResults_ColonRunIDIsRefusedOnGet(t *testing.T) {
	s := newCandidateResultStore(t)
	require.NoError(t, s.db.Set([]byte("metadata_candidate_result:R1:b1:x"), []byte(`{"book_id":"x"}`), pebble.Sync))
	_, err := s.GetCandidateResults("R1:b1")
	assert.Error(t, err, "run id R1:b1 would read the row filed under run R1, book b1:x")
}
