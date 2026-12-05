// file: internal/plugins/maintenance/deps_t6g5_typednil_test.go
// version: 0.1.0
// guid: b2d7a4f8-1c93-4e65-9a0b-6f3e8d5c7a21
// last-edited: 2026-11-28

package maintenance

import (
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// A typed nil host or store (a nil pointer inside the interface) is as unset as a
// nil one: group 5 leaves Store and NewWriter unset, which t6g5Kinds refuses at
// the first run, instead of building a store whose every call dereferences it.
func TestNewT6G5Deps_ATypedNilInputLeavesTheGroupUnwired(t *testing.T) {
	s, host, _ := g5Fixture(t)
	wired := newT6G5Deps(s, host, g1TestKey)
	require.NotNil(t, wired.Store)
	require.NotNil(t, wired.NewWriter)

	for name, d := range map[string]t6g5Deps{
		"host typed nil": newT6G5Deps(s, (*g5TestHost)(nil), g1TestKey),
		"src typed nil":  newT6G5Deps((*database.PebbleStore)(nil), host, g1TestKey),
		"host nil":       newT6G5Deps(s, nil, g1TestKey),
	} {
		require.Nil(t, d.Store, name)
		require.Nil(t, d.NewWriter, name)
		require.Equal(t, g1TestKey, d.ScanKey, name)
	}
}
