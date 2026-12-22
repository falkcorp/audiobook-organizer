// file: internal/books/store/memdb_watch_test.go
// guid: 5b8082d4-1839-4f20-b9ae-053a0a61abe0

package store

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// The memdb must be built on third_party/go-immutable-radix. The upstream
// library gives every index node and entry its own channel, about 1.2 GB for a
// library of 800K files, to support watches this repo never uses. Losing the
// replace line in go.mod would compile, pass every other test and bring that
// back.
func TestMemdbHasNoWatchChannels(t *testing.T) {
	m, err := NewMemStore()
	require.NoError(t, err)
	seedMemStore(t, m, []Book{{ID: "b1", Title: "Year One"}}, []BookFile{{ID: "f1", BookID: "b1"}}, nil, nil)

	txn := m.db.Txn(false)
	defer txn.Abort()
	it, err := txn.Get(memTableBookFiles, memIdxID)
	require.NoError(t, err)
	require.NotNil(t, it.Next(), "fixture check: the row is there")
	require.Nil(t, it.WatchCh(), "go.mod must replace hashicorp/go-immutable-radix with third_party/go-immutable-radix")

	ch, _, err := txn.FirstWatch(memTableBookFiles, memIdxID, "f1")
	require.NoError(t, err)
	require.Nil(t, ch)
}
