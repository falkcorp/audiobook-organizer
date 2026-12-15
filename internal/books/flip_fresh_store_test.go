// file: internal/books/flip_fresh_store_test.go
// guid: b37d8afc-3f17-470e-aaad-eb39c4bbef9f

package books

import (
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
)

// TestFlipFreshStore: a flipped boot of a store with no settings blob (a new
// install before its first save).
//
// The bootstrap key lifetime is at core's default, 8h, which
// bootstrap_key_ttl holds and bootstrap_key_ttl_days (whole days) cannot. Both
// HEAD rows name core.auth.bootstrap.key_ttl, so the value reaches HEAD's
// Config through bootstrap_key_ttl and nothing is lost: the boot logs no error
// for it and lists no unrepresentable setting.
//
// The wizard's first save of the library root writes root_dir, which since
// the F7-09 flip is the books-library entry of core.library.roots (R13): the
// live root follows it, and nothing is written to a settings blob.
func TestFlipFreshStore(t *testing.T) {
	work := copyR2Store(t)
	r2StoreSeed(t, work, func(s *database.PebbleStore) {
		require.NoError(t, s.DeleteSetting("config_blob"))
	})
	lib := filepath.Join(tempDir(t), "gotham-library")

	r2StoreRun(t, work, func(c *composed) {
		snap := config.Snapshot()
		require.Equal(t, "8h", snap.BootstrapKeyTTL, "the default bootstrap key lifetime is not projected")
		require.Zero(t, snap.BootstrapKeyTTLDays)
		for line := range strings.SplitSeq(c.newLog.String(), "\n") {
			if strings.Contains(line, "bootstrap_key_ttl") && strings.Contains(strings.ToUpper(line), "ERROR") {
				t.Errorf("a boot at the default bootstrap key lifetime logged an error: %s", line)
			}
		}
		in := c.mod.boundConfig.Load()
		require.NotNil(t, in, "the boot bound no Facade")
		blob, err := c.store.GetSetting("config_blob")
		require.True(t, err != nil || blob == nil, "the boot wrote a settings blob before any save: the cell no longer saves into nothing")

		_, err, _ = putUpdate(t, config.Current(), map[string]any{"root_dir": lib, "setup_complete": true})
		require.NoError(t, err)
		require.Equal(t, lib, libroot.Dir(), "the first root save is not the live root")
		require.Equal(t, lib, booksLibraryEntry(t, in.acc).Path, "the first root save did not reach core.library.roots")
		require.Nil(t, blobMember(t, c.store, "root_dir"), "the first root save wrote the settings blob")
	})
}
