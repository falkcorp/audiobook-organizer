// file: internal/scanner/incremental_digest_test.go
// guid: 7e3d9dd7-4356-4741-a928-56bfe8be6900

package scanner

import (
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/stretchr/testify/require"
	"os"
	"testing"
)

func TestIncrementalDigestMissingRow(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "audio")
	require.NoError(t, err)
	defer f.Close()
	calls := 0
	ctx := t.Context()
	digest := func() {
		info, err := f.Stat()
		require.NoError(t, err)
		_, err = incrementalDigest(ctx, f, info, func(*os.File, int64) (string, error) { calls++; return "hash", nil })
		require.NoError(t, err)
	}
	release := AcquireScanCache(map[string]database.ScanCacheEntry{})
	defer release()
	digest()
	digest()
	require.Equal(t, 1, calls)
	_, err = f.WriteString("changed")
	require.NoError(t, err)
	digest()
	require.Equal(t, 2, calls)
	ctx = withRunScanCache(t.Context(), nil)
	digest()
	require.Equal(t, 3, calls)
	require.NotNil(t, scanCacheFor(t.Context()))
	ctx = t.Context()
	full := AcquireScanCache(nil)
	defer full()
	digest()
	require.Equal(t, 4, calls)
}
