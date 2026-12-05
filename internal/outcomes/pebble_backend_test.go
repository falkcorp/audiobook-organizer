// file: internal/outcomes/pebble_backend_test.go
// version: 1.0.0
// guid: 5c8d2e70-1f94-4b3a-a6e1-0d7b9c4f3a25
// last-edited: 2026-11-29

package outcomes

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// The ledger over the real Pebble handle, including the prefix bound: a book id
// that is a prefix of another ("bat" / "batman") must not read the other's rows.
func TestLedgerOverPebble(t *testing.T) {
	st, err := database.NewPebbleStore(filepath.Join(t.TempDir(), "db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	l := New(NewPebbleBackend(st.DB()))
	ctx := context.Background()

	require.NoError(t, l.Record(ctx, Entry{BookID: "bat", Stage: StageTagWrite, Result: ResultFailed, Reason: ReasonWriteError}))
	require.NoError(t, l.Record(ctx, Entry{BookID: "batman", Stage: StageTagWrite, Result: ResultFailed, Reason: ReasonLockFailed}))

	h, err := l.Failures("bat", StageTagWrite, 0)
	require.NoError(t, err)
	assert.Len(t, h, 1)
	failed, err := l.FailedBooks(StageTagWrite)
	require.NoError(t, err)
	assert.Equal(t, map[string]Reason{"bat": ReasonWriteError, "batman": ReasonLockFailed}, failed)

	require.NoError(t, l.Record(ctx, Entry{BookID: "bat", Stage: StageTagWrite, Result: ResultOK}))
	failed, _ = l.FailedBooks(StageTagWrite)
	assert.Equal(t, map[string]Reason{"batman": ReasonLockFailed}, failed)
}
