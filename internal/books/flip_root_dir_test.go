// file: internal/books/flip_root_dir_test.go
// guid: e904a857-d9ee-45b1-a58e-85b889d73e96

package books

import (
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	coreconfig "github.com/falkcorp/mediacore/config"
	"github.com/falkcorp/mediacore/library"
)

// blobMember is one top-level member of the settings blob books' store holds
// now, nil when the member (or the blob) is absent.
func blobMember(t *testing.T, s database.SettingsStore, name string) json.RawMessage {
	t.Helper()
	row, err := s.GetSetting("config_blob")
	if err != nil || row == nil {
		return nil
	}
	var m map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(row.Value), &m), "the settings blob is not a JSON object")
	return m[name]
}

// viewOf is the Facade's view of one setting.
func viewOf(t *testing.T, f config.Facade, name string) config.KeyView {
	t.Helper()
	for _, k := range f.View().Keys {
		if k.Name == name {
			return k
		}
	}
	t.Fatalf("the view lists no %s", name)
	return config.KeyView{}
}

// booksLibraryEntry is the books-library entry of core.library.roots as acc
// holds it now.
func booksLibraryEntry(t *testing.T, acc interface {
	Lookup(p coreconfig.Path) (coreconfig.KeyState, bool)
}) library.RootSpec {
	t.Helper()
	st, ok := acc.Lookup(roots.KeyRoots)
	require.True(t, ok, "core.library.roots is not declared")
	specs, err := roots.DecodeRoots(st.Effective)
	require.NoError(t, err)
	for _, sp := range specs {
		if sp.ID == roots.BooksLibraryRoot {
			return sp
		}
	}
	t.Fatalf("core.library.roots holds no %s entry: %s", roots.BooksLibraryRoot, st.Effective)
	return library.RootSpec{}
}

// TestFlipStoredLibraryRootIsTheBootedRoot (05-config 1.12.1 "Class-i
// fields", 05-library 5L.4 step 1 and 5L.10, ruling R13): root_dir is class i.
// M6 moved it from the settings blob into core.library.roots' books-library
// entry (the R2 fixture's generator ran M6, so its store holds the entry), and
// from then on that entry is the root: with no --dir and no
// ABO_CORE_LIBRARY_ROOTS (how production runs) the boot's root is the stored
// entry; a save of root_dir (the first-run wizard's key) writes the entry and
// the live root follows it without a restart; and a root that is not absolute
// is refused with nothing written. AUDIOBOOK_ROOT_DIR, which an older shipped
// unit sets and no build ever read, does not stop the boot, is not the root,
// and is named in a warning that says to delete it.
func TestFlipStoredLibraryRootIsTheBootedRoot(t *testing.T) {
	moved := filepath.Join(tempDir(t), "arkham-library")
	work := copyR2Store(t)
	t.Setenv("AUDIOBOOK_ROOT_DIR", filepath.Join(tempDir(t), "stale-unit-library"))

	r2StoreRun(t, work, func(c *composed) {
		logged := c.newLog.String()
		require.Contains(t, logged, "AUDIOBOOK_ROOT_DIR", "the unread AUDIOBOOK_ROOT_DIR was not warned about")
		require.Contains(t, logged, "delete it: no build ever read it; the library root is the stored setting")

		in := c.mod.gapFillIn.Load()
		require.NotNil(t, in, "the boot bound no Facade")
		stored := booksLibraryEntry(t, in.acc).Path
		require.NotEmpty(t, stored, "the fixture's store holds no books-library root")
		require.Equal(t, stored, libroot.Dir(), "the booted root is not the stored books-library entry")

		f := config.Current()
		require.NotNil(t, f)

		// A save of a new root is a write of core.library.roots' entry.
		_, err, _ := putUpdate(t, f, map[string]any{"root_dir": moved})
		require.NoError(t, err)
		require.Equal(t, moved, booksLibraryEntry(t, in.acc).Path, "the saved root did not reach core.library.roots")
		require.Equal(t, moved, libroot.Dir(), "the live root did not follow the saved one")

		// A root that is not absolute is refused, naming the setting, and writes nothing.
		err = mustRefuse(t, f, map[string]any{"root_dir": "relative/library"})
		require.Contains(t, err.Error(), "root_dir")
		require.Equal(t, moved, libroot.Dir())
		require.Equal(t, moved, booksLibraryEntry(t, in.acc).Path)
	})
}

// TestFlipOperatorLibraryRootOverlaysTheStoredRoot (05-config 1.12.1 with the
// lock rule of C11): an operator layer that names core.library.roots (here
// ABO_CORE_LIBRARY_ROOTS, ROOT_DIR's canonical name) is authoritative over the
// root the store holds, so a save of root_dir is refused as locked.
func TestFlipOperatorLibraryRootOverlaysTheStoredRoot(t *testing.T) {
	operator := filepath.Join(tempDir(t), "blackgate-library")
	work := copyR2Store(t)
	rootsEnv := fmt.Sprintf(`[{"id":"books-library","path":%q,"role":"library","owner":"books","min_free":0}]`, operator)
	t.Setenv("ABO_CORE_LIBRARY_ROOTS", rootsEnv)

	r2StoreRun(t, work, func(c *composed) {
		require.Equal(t, operator, libroot.Dir(), "the operator's library root does not win over the stored one")
		f := config.Current()
		require.NotNil(t, f)
		_, err, moved := putUpdate(t, f, map[string]any{"root_dir": filepath.Join(tempDir(t), "arkham-library")})
		var locked *coreconfig.LockedError
		require.ErrorAs(t, err, &locked, "a save of root_dir over an operator lock")
		require.False(t, moved, "a refused save moved the generation")
		require.Equal(t, operator, libroot.Dir())
	})
}
