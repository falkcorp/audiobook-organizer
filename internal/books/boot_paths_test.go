// file: internal/books/boot_paths_test.go
// version: 1.0.0
// guid: 6c0d93e8-1f52-4b7a-a4e6-d59b8c27f013
// last-edited: 2026-11-20

package books

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/config"
	coreconfig "github.com/falkcorp/mediacore/config"
	"github.com/falkcorp/mediacore/kernel"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// bootPathsSandbox is a state directory the resolution adopts, a working
// directory with nothing in it, a home with no settings file, and no store path
// in the environment: the ground each boot-path cell starts from.
func bootPathsSandbox(t *testing.T) (state, cwd, home string) {
	t.Helper()
	state = sandboxStateDirAt(t, filepath.Join(t.TempDir(), "state"))
	cwd, home = t.TempDir(), t.TempDir()
	t.Chdir(cwd)
	t.Setenv("HOME", home)
	t.Setenv(storagePathEnv, "")
	require.NoError(t, os.Unsetenv(storagePathEnv))
	return state, cwd, home
}

func resolveBoot(t *testing.T, boot BootInputs) (string, string, error) {
	t.Helper()
	return ResolveBootPaths(context.Background(), Module(), boot)
}

// With no layer naming a store and none left behind, the store is core's
// default under the state directory.
func TestResolveBootPaths_NoLayerNoFileIsTheStateDirDefault(t *testing.T) {
	state, _, _ := bootPathsSandbox(t)
	db, dir, err := resolveBoot(t, BootInputs{})
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(state, "storage", "main.pebble"), db)
	assert.Equal(t, state, dir)
	assert.Equal(t, state, config.SecureStateDir(), "the resolved directory is the one the key and token are looked for in")
}

// HEAD's --db defaulted to ./audiobooks.pebble. When no layer names a store and
// that one exists, opening core's default would serve an empty library that
// looks healthy: the boot refuses, naming the file and the variable that keeps
// it.
func TestResolveBootPaths_OrphanedStoreInTheWorkingDirectoryIsRefused(t *testing.T) {
	_, cwd, _ := bootPathsSandbox(t)
	require.NoError(t, os.Mkdir(filepath.Join(cwd, "audiobooks.pebble"), 0o700))
	_, _, err := resolveBoot(t, BootInputs{})
	require.Error(t, err)
	legacy, aerr := filepath.Abs("audiobooks.pebble")
	require.NoError(t, aerr)
	assert.Contains(t, err.Error(), legacy)
	assert.Contains(t, err.Error(), "ABO_CORE_STORAGE_PATH")
}

// The orphan rule fires only when nothing named a store: any layer (the
// environment here, --db below) is the operator's answer.
func TestResolveBootPaths_ANamedStoreIsNotOrphanRefused(t *testing.T) {
	_, cwd, _ := bootPathsSandbox(t)
	require.NoError(t, os.Mkdir(filepath.Join(cwd, "audiobooks.pebble"), 0o700))
	named := filepath.Join(t.TempDir(), "gotham.pebble")
	t.Setenv(storagePathEnv, named)
	db, _, err := resolveBoot(t, BootInputs{})
	require.NoError(t, err)
	assert.Equal(t, named, db)

	other := filepath.Join(t.TempDir(), "arkham.pebble")
	t.Setenv(storagePathEnv, "")
	require.NoError(t, os.Unsetenv(storagePathEnv))
	db, _, err = resolveBoot(t, BootInputs{Flags: map[coreconfig.Path]string{"core.storage.path": other}})
	require.NoError(t, err)
	assert.Equal(t, other, db)
}

// The production unit names the store in the environment only
// (deploy/audiobook-organizer.service: ABO_CORE_STORAGE_PATH, no --db). That
// layer alone, and the same value repeated as --db, resolve to it with none of
// core's "layers differ" refusals.
func TestResolveBootPaths_TheProductionUnitsStorageEnvResolves(t *testing.T) {
	state, cwd, _ := bootPathsSandbox(t)
	// A stale HEAD store beside the working directory must not matter here.
	require.NoError(t, os.Mkdir(filepath.Join(cwd, "audiobooks.pebble"), 0o700))
	prod := filepath.Join(t.TempDir(), "audiobooks.pebble")
	t.Setenv(storagePathEnv, prod)

	db, dir, err := resolveBoot(t, BootInputs{})
	require.NoError(t, err)
	assert.Equal(t, prod, db)
	assert.Equal(t, state, dir)

	db, _, err = resolveBoot(t, BootInputs{Flags: map[coreconfig.Path]string{"core.storage.path": prod}})
	require.NoError(t, err, "the unit's env and an explicit --db of the same path must agree")
	assert.Equal(t, prod, db)
}

// A HEAD-keyed settings file at the place HEAD read one by default is refused
// by name, whichever of the two extensions it has; --config names the
// operator file explicitly and is core's to judge.
func TestResolveBootPaths_HEADHomeSettingsFileIsRefused(t *testing.T) {
	for _, name := range []string{".audiobook-organizer.yaml", ".audiobook-organizer.yml"} {
		t.Run(name, func(t *testing.T) {
			_, _, home := bootPathsSandbox(t)
			p := filepath.Join(home, name)
			require.NoError(t, os.WriteFile(p, []byte("root_dir: /x\n"), 0o600))
			_, _, err := resolveBoot(t, BootInputs{})
			require.Error(t, err)
			assert.Contains(t, err.Error(), p)
			assert.Contains(t, err.Error(), "ABO_CONFIG")

			// An explicit operator file is not this refusal's business.
			op := filepath.Join(t.TempDir(), "operator.yaml")
			require.NoError(t, os.WriteFile(op, []byte("{}\n"), 0o600))
			_, _, err = resolveBoot(t, BootInputs{ConfigFile: op})
			if err != nil {
				assert.NotContains(t, err.Error(), p)
			}
		})
	}
}

// The boot refuses the HEAD home file once, with the text it has always had
// (F7-09 D6 r3 item 1): ResolveBootPaths and OperatorAppConfig reach the refusal
// through the one function config check also runs, so the wording is pinned here
// byte for byte (the golden is the text at 4475396e9, with the file's path).
func TestBoot_RefusesTheHEADHomeFileOnceWithTheSameText(t *testing.T) {
	for name, boot := range map[string]func(t *testing.T) error{
		"ResolveBootPaths": func(t *testing.T) error {
			_, _, err := resolveBoot(t, BootInputs{})
			return err
		},
		"OperatorAppConfig": func(t *testing.T) error {
			_, err := OperatorAppConfig(t.Context(), Module(), BootInputs{})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, home := bootPathsSandbox(t)
			p := filepath.Join(home, ".audiobook-organizer.yaml")
			require.NoError(t, os.WriteFile(p, []byte("root_dir: /x\n"), 0o600))
			err := boot(t)
			require.Error(t, err)
			want := "books: " + p + " is a settings file HEAD read by default and nothing reads it any more, and the cutover does not import it: " +
				"move its settings to ABO_* environment names or to an operator file with canonical keys (--config <file> or ABO_CONFIG), " +
				"then delete it"
			assert.Equal(t, want, err.Error())
			assert.Equal(t, 1, strings.Count(err.Error(), p), "the file is named once")
		})
	}
}

// The HEAD home file refusal is a config refusal: the boot exits 78, as it does
// for a retired name, so a supervisor that does not restart on 78 does not loop
// on a file the operator must move (F7-09 D6 r4 m1). Before, only the retired
// name carried config.ErrRetiredName, so the home file alone exited 1 and joined
// with a retired name exited 78. Cells: the home file alone, a retired name
// alone, both joined, and neither (not a config refusal). Mutant: return the
// home-file refusal as a plain fmt.Errorf and the first cell fails.
func TestRefuseOperatorLayers_ExitCodeClass(t *testing.T) {
	setup := func(t *testing.T, homeFile, retiredEnv bool) error {
		t.Helper()
		_, _, home := bootPathsSandbox(t)
		if homeFile {
			require.NoError(t, os.WriteFile(filepath.Join(home, ".audiobook-organizer.yaml"), []byte("root_dir: /x\n"), 0o600))
		}
		if retiredEnv {
			t.Setenv(oldOpenAIEnv, "https://gotham.invalid")
		}
		return RefuseOperatorLayers("", os.Environ())
	}
	for _, c := range []struct {
		name              string
		homeFile, retired bool
		want              int
	}{
		{"the home file alone", true, false, kernel.ExitConfig},
		{"a retired name alone", false, true, kernel.ExitConfig},
		{"both, joined", true, true, kernel.ExitConfig},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := setup(t, c.homeFile, c.retired)
			require.Error(t, err)
			assert.Equal(t, c.want, kernel.ExitCode(err), "%v", err)
		})
	}
	t.Run("neither is no refusal", func(t *testing.T) {
		assert.NoError(t, setup(t, false, false))
	})
	t.Run("a plain error stays exit 1", func(t *testing.T) {
		assert.Equal(t, 1, kernel.ExitCode(os.ErrNotExist))
	})
}

// The key is looked for where the checkpoint's state-file table says it is,
// in the default layout (key in the state directory) and in the fallback one
// (key still beside the store, state directory elsewhere): one rule, two
// readers.
func TestEncryptionKeyIsFoundWhereTheCheckpointSavesIt(t *testing.T) {
	key := bytes.Repeat([]byte{5}, 32)
	for _, tc := range []struct {
		name       string
		inStateDir bool
	}{{"default layout: key in the state directory", true}, {"fallback layout: key beside the store", false}} {
		t.Run(tc.name, func(t *testing.T) {
			state, store := t.TempDir(), filepath.Join(t.TempDir(), "gotham.pebble")
			require.NoError(t, os.MkdirAll(filepath.Dir(store), 0o700))
			holder := filepath.Dir(store)
			if tc.inStateDir {
				holder = state
			}
			require.NoError(t, os.WriteFile(database.EncryptionKeyPath(holder), key, 0o600))

			var saved string
			for _, f := range StateFiles(state, store) {
				if f.Label == "encryption_key" {
					saved = f.Path
				}
			}
			assert.Equal(t, database.EncryptionKeyPath(holder), saved, "the checkpoint saves a different file than the one holding the key")
			assert.Equal(t, holder, database.FindEncryptionKey(state, legacyKeyDir(store)), "the boot's guard looks somewhere else")
			require.NoError(t, database.InitEncryption(state, legacyKeyDir(store)))
		})
	}
}

// Standalone openers (the op-runner child, the live-restore verifier) open a
// store the flip has raised only when they plan the flip's levels: the plain
// options refuse it as a store newer than the build, StandaloneOptions open it.
//
// The raised store is the frozen one R2 leaves (testdata/r2store).
func TestStandaloneOptionsOpenAFlippedStore(t *testing.T) {
	dbPath := r2StoreDB(copyR2Store(t))

	st, err := database.OpenStandalone(dbPath, StandaloneOptions(database.StandaloneOptions{}))
	require.NoError(t, err, "the flip's levels were not planned")
	require.NoError(t, st.Close())

	_, err = database.OpenStandalone(dbPath, database.StandaloneOptions{})
	require.Error(t, err, "a standalone open that does not plan the flip's levels accepted a raised store")
}

// An explicit --db that names a different store than the unit's environment is
// the operator's newest word (flags sit above the environment in the layer
// order, 05-config 1.12.4): the flag's store is opened, the environment's is
// not, and the boot does not refuse. Pinned deliberately so a change to that
// precedence shows up here.
func TestResolveBootPaths_DifferingFlagAndEnvTheFlagWins(t *testing.T) {
	bootPathsSandbox(t)
	fromEnv := filepath.Join(t.TempDir(), "from-env.pebble")
	fromFlag := filepath.Join(t.TempDir(), "from-flag.pebble")
	t.Setenv(storagePathEnv, fromEnv)
	db, _, err := resolveBoot(t, BootInputs{Flags: map[coreconfig.Path]string{"core.storage.path": fromFlag}})
	require.NoError(t, err)
	assert.Equal(t, fromFlag, db)
}

// Ruling B: a --config file holding HEAD's flat keys is refused by file and key
// name, never a value, even for keys core would only warn about; a file of
// canonical keys passes this check.
func TestResolveBootPaths_ConfigFileWithHEADKeysIsRefused(t *testing.T) {
	bootPathsSandbox(t)
	dir := t.TempDir()
	head := filepath.Join(dir, "head.yaml")
	require.NoError(t, os.WriteFile(head, []byte("root_dir: /srv/gotham-secret-path\nconcurrent_scans: 3\n"), 0o600))
	_, _, err := resolveBoot(t, BootInputs{ConfigFile: head})
	require.Error(t, err)
	assert.Contains(t, err.Error(), head)
	assert.Contains(t, err.Error(), "root_dir")
	assert.NotContains(t, err.Error(), "gotham-secret-path", "the refusal names a value")

	canonical := filepath.Join(dir, "operator.yaml")
	require.NoError(t, os.WriteFile(canonical, []byte("core:\n  log:\n    level: warn\n"), 0o600))
	_, _, err = resolveBoot(t, BootInputs{ConfigFile: canonical})
	if err != nil {
		assert.NotContains(t, err.Error(), "flat key names")
	}
}

// ResolveBootPathsReadOnly resolves what ResolveBootPaths does where the state
// directory exists, and where it does not it refuses and creates nothing:
// ResolveBootPaths makes the directory, as the boot would.
func TestResolveBootPathsReadOnly_ResolvesAnExistingStateDirAndCreatesNone(t *testing.T) {
	state, _, _ := bootPathsSandbox(t)
	wantDB, wantDir, err := ResolveBootPaths(context.Background(), Module(), BootInputs{})
	require.NoError(t, err)
	db, dir, err := ResolveBootPathsReadOnly(context.Background(), Module(), BootInputs{})
	require.NoError(t, err)
	assert.Equal(t, wantDB, db)
	assert.Equal(t, wantDir, dir)
	assert.Equal(t, state, dir)

	// A state directory that does not exist: refused, not created.
	root := t.TempDir()
	missing := filepath.Join(root, "batcave", "state")
	t.Setenv(config.SecureStateDirEnv, missing)
	config.ResetStateDirForTest()
	_, _, err = ResolveBootPathsReadOnly(context.Background(), Module(), BootInputs{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no state directory exists")
	_, serr := os.Lstat(filepath.Join(root, "batcave"))
	assert.True(t, os.IsNotExist(serr), "the read-only resolve created %s: %v", filepath.Join(root, "batcave"), serr)

	// The create-mode resolve makes it (the control).
	_, _, err = ResolveBootPaths(context.Background(), Module(), BootInputs{})
	require.NoError(t, err)
	_, serr = os.Stat(missing)
	assert.NoError(t, serr, "ResolveBootPaths creates the state directory")
}
