// file: internal/books/legacy_file_cleanup_test.go
// guid: 0c6d2e91-7a4b-4f35-b8d1-e25f9a07c3b6

package books

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/mediacore/app"
	"github.com/falkcorp/mediacore/coretest/crashmatrix"
	"github.com/falkcorp/mediacore/module"
)

// recordingState is a module.StateFS over the real disk that records each
// labelled call, as the kernel's handle does (an absent path: RemoveAll
// succeeds, Remove answers fs.ErrNotExist).
type recordingState struct {
	mu    sync.Mutex
	calls []string // "<label> <path>"
	fail  error
}

func (s *recordingState) record(label, p string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, label+" "+p)
}

func (s *recordingState) Remove(_ context.Context, label, p string) error {
	s.record(label, p)
	if s.fail != nil {
		return s.fail
	}
	return os.Remove(p)
}

func (s *recordingState) RemoveAll(_ context.Context, label, p string) error {
	s.record(label, p)
	if s.fail != nil {
		return s.fail
	}
	return os.RemoveAll(p)
}

// legacyLayout plants HEAD's files: the key in the state directory and in the
// store's directory, and library.bleve (a tree) with its marker beside the
// store.
func legacyLayout(t *testing.T) (stateDir, dbPath string) {
	t.Helper()
	root := t.TempDir()
	stateDir, dbPath = filepath.Join(root, "state"), filepath.Join(root, "appdata", "audiobooks.pebble")
	for _, p := range []string{
		database.EncryptionKeyPath(stateDir),
		database.EncryptionKeyPath(filepath.Dir(dbPath)),
		filepath.Join(filepath.Dir(dbPath), legacyIndexName, "store", "root.bolt"),
		filepath.Join(filepath.Dir(dbPath), legacyIndexMarker),
		filepath.Join(dbPath, "MANIFEST-000001"),
	} {
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o700))
		require.NoError(t, os.WriteFile(p, []byte("penguin"), 0o600))
	}
	return stateDir, dbPath
}

func gone(t *testing.T, p string) bool {
	t.Helper()
	_, err := os.Lstat(p)
	return errors.Is(err, fs.ErrNotExist)
}

// TestLegacyFileCleanup (05-storage §5S.10): with the keyring exported the
// hook deletes HEAD's key from the state directory and the store's directory,
// and library.bleve with its marker, each under its label; while the keyring
// is not exported it keeps both keys and still deletes the index; the store is
// never touched; a hook that cannot delete logs and does not fail the boot.
func TestLegacyFileCleanup(t *testing.T) {
	log := slog.New(slog.DiscardHandler)

	t.Run("keyring exported: everything goes", func(t *testing.T) {
		stateDir, dbPath := legacyLayout(t)
		st := &recordingState{}
		h := legacyCleanupHook(legacyCleanup{state: st, keyringExported: func() bool { return true }, stateDir: stateDir, dbPath: dbPath, log: log})
		require.Equal(t, "books.legacy-file-cleanup", h.Name)
		require.NoError(t, h.Start(t.Context()))
		dbDir := filepath.Dir(dbPath)
		for _, p := range []string{database.EncryptionKeyPath(stateDir), database.EncryptionKeyPath(dbDir),
			filepath.Join(dbDir, legacyIndexName), filepath.Join(dbDir, legacyIndexMarker)} {
			assert.True(t, gone(t, p), "%s survived", p)
		}
		assert.False(t, gone(t, filepath.Join(dbPath, "MANIFEST-000001")), "the store was touched")
		assert.Contains(t, st.calls, legacyKeyLabel+" "+database.EncryptionKeyPath(stateDir))
		assert.Contains(t, st.calls, legacyKeyLabel+" "+database.EncryptionKeyPath(dbDir))
		assert.Contains(t, st.calls, legacyIndexLabel+" "+filepath.Join(dbDir, legacyIndexName))
		assert.Contains(t, st.calls, legacyIndexLabel+" "+filepath.Join(dbDir, legacyIndexMarker))

		// The next boot finds nothing to delete and does not fail.
		require.NoError(t, h.Start(t.Context()))
	})

	t.Run("keyring not exported: the keys stay, the index goes", func(t *testing.T) {
		stateDir, dbPath := legacyLayout(t)
		st := &recordingState{}
		h := legacyCleanupHook(legacyCleanup{state: st, keyringExported: func() bool { return false }, stateDir: stateDir, dbPath: dbPath, log: log})
		require.NoError(t, h.Start(t.Context()))
		dbDir := filepath.Dir(dbPath)
		assert.False(t, gone(t, database.EncryptionKeyPath(stateDir)), "the key was deleted before the keyring's export")
		assert.False(t, gone(t, database.EncryptionKeyPath(dbDir)), "the key was deleted before the keyring's export")
		assert.True(t, gone(t, filepath.Join(dbDir, legacyIndexName)))
		assert.True(t, gone(t, filepath.Join(dbDir, legacyIndexMarker)))
		for _, c := range st.calls {
			assert.NotContains(t, c, legacyKeyLabel, "a key deletion was attempted")
		}
	})

	t.Run("a nil export probe keeps the keys", func(t *testing.T) {
		stateDir, dbPath := legacyLayout(t)
		h := legacyCleanupHook(legacyCleanup{state: &recordingState{}, stateDir: stateDir, dbPath: dbPath, log: log})
		require.NoError(t, h.Start(t.Context()))
		assert.False(t, gone(t, database.EncryptionKeyPath(stateDir)))
	})

	t.Run("an I/O error is logged, never a failed boot", func(t *testing.T) {
		stateDir, dbPath := legacyLayout(t)
		st := &recordingState{fail: errors.New("Bane broke the disk")}
		h := legacyCleanupHook(legacyCleanup{state: st, keyringExported: func() bool { return true }, stateDir: stateDir, dbPath: dbPath, log: log})
		require.NoError(t, h.Start(t.Context()))
		assert.False(t, gone(t, database.EncryptionKeyPath(stateDir)))
	})

	t.Run("a store in the state directory is one root", func(t *testing.T) {
		stateDir := t.TempDir()
		c := legacyCleanup{stateDir: stateDir, dbPath: filepath.Join(stateDir, "audiobooks.pebble")}
		assert.Equal(t, []string{filepath.Clean(stateDir)}, c.roots())
	})
}

// legacyCleanupModule is books' storage declaration plus the cleanup hook alone
// (books' Register builds the server, which reads process-wide state the kit's
// concurrent boots would share; see TestBootCrashMatrix_ABO). The keyring is
// taken as exported so both writers run.
type legacyCleanupModule struct {
	booksStorage
	f crashmatrix.Fixture
}

func (m legacyCleanupModule) Register(r *module.Registrar) error {
	r.Hook(legacyCleanupHook(legacyCleanup{
		state: r.Deps().State, keyringExported: func() bool { return true },
		stateDir: m.f.StateDir, dbPath: m.f.DBDir, log: slog.New(slog.DiscardHandler),
	}))
	return r.Err()
}

// legacyCleanupScenario is a fresh install beside HEAD's leftovers: the key
// (the fixture's state directory has one), library.bleve two levels deep and
// its marker beside the store.
func legacyCleanupScenario(t *testing.T) crashmatrix.Scenario {
	t.Helper()
	root := tempDir(t)
	f := crashmatrix.Fixture{Name: "r3-legacy-file-cleanup", StateDir: filepath.Join(root, "state"), DBDir: filepath.Join(root, "db", "audiobooks.pebble")}
	dbDir := filepath.Dir(f.DBDir)
	for _, p := range []string{
		database.EncryptionKeyPath(f.StateDir),
		filepath.Join(dbDir, legacyIndexName, "store", "root.bolt"),
		filepath.Join(dbDir, legacyIndexName, "index_meta.json"),
		filepath.Join(dbDir, legacyIndexMarker),
	} {
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o700))
		require.NoError(t, os.WriteFile(p, []byte("riddler"), 0o600))
	}
	mod := legacyCleanupModule{f: f}
	return crashmatrix.Scenario{
		Build: func(_ testing.TB, inj *crashmatrix.Injector) error {
			_, err := inj.New(context.Background(), app.Options{
				AppID: AppID, Logger: slog.New(slog.DiscardHandler), StorageStateFiles: StateFiles(f.DBDir),
			}, mod)
			return err
		},
		Fixtures: []crashmatrix.Fixture{f},
		Rows: []crashmatrix.Row{
			{Phase: "start hooks", Writer: "books.legacy-file-cleanup: HEAD's .encryption_key (Deps.State.Remove)", Labels: []string{legacyKeyLabel}, Retried: true},
			{Phase: "start hooks", Writer: "books.legacy-file-cleanup: HEAD's library.bleve and its marker (Deps.State.RemoveAll)", Labels: []string{legacyIndexLabel}, Retried: true},
		},
	}
}

// TestBootCrashMatrix_LegacyFileCleanup is the "R3 legacy-file-cleanup"
// scenario of ABO's boot crash matrix (05-storage §5S.3.16): the boot broken
// at every durable operation of both deletions, by a kill and by ENOSPC and
// EACCES, then rebooted: the next boot reaches readiness with the kit's
// invariants held (the hook never fails the boot). The census first checks the
// kit sees both labels. That a later boot finishes a broken cleanup is
// TestLegacyFileCleanup's (each deletion is idempotent and retried).
func TestBootCrashMatrix_LegacyFileCleanup(t *testing.T) {
	if testing.Short() {
		t.Skip("the boot crash matrix: extraction-gates runs it")
	}
	s := legacyCleanupScenario(t)
	observed := crashmatrix.Observed(t, s)
	missing, stale := crashmatrix.Unobserved(s.Rows, observed, nil)
	require.Empty(t, missing, "a cleanup label the kit never saw")
	require.Empty(t, stale)
	crashmatrix.Run(t, s)
}
