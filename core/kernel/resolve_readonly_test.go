// file: core/kernel/resolve_readonly_test.go
// version: 1.0.0
// guid: 7d3dd56c-8889-4869-a4e4-50256bc3989f
// last-edited: 2026-11-29

package kernel

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/falkcorp/mediacore/storage"
)

// pathsUnder is every path under root, sorted: what a resolve that creates
// nothing must leave unchanged.
func pathsUnder(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	if err := filepath.WalkDir(root, func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		out = append(out, p)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	slices.Sort(out)
	return out
}

// TestResolveStorageReadOnly_CreatesNothing: a read-only command's resolve
// only looks at the state directory candidates. An existing state directory
// resolves as ResolveStorage does. A missing one refuses with the way out and
// is not created, whether it is named (the env) or the compiled default, and
// the fallback beside the store is taken only where it already holds the
// swap lock; without one the resolve refuses rather than let the open create
// the lock's file beside the store.
func TestResolveStorageReadOnly_CreatesNothing(t *testing.T) {
	t.Run("existing state directory", func(t *testing.T) {
		h := newSwapHost(t)
		if err := os.MkdirAll(h.state, 0o700); err != nil {
			t.Fatal(err)
		}
		c := h.resolvable()
		before := pathsUnder(t, filepath.Dir(h.state))
		db, state, err := ResolveStorageReadOnly(h.ctx, c)
		if err != nil || state != h.state {
			t.Fatalf("ResolveStorageReadOnly = %q, %q, %v; want the state directory %q", db, state, err, h.state)
		}
		wdb, wstate, werr := ResolveStorage(h.ctx, c, "")
		if werr != nil || wdb != db || wstate != state {
			t.Fatalf("ResolveStorage = %q, %q, %v; the read-only resolve gave %q, %q", wdb, wstate, werr, db, state)
		}
		if after := pathsUnder(t, filepath.Dir(h.state)); !slices.Equal(before, after) {
			t.Fatalf("the resolve changed the tree:\nbefore %v\nafter  %v", before, after)
		}
	})

	t.Run("named state directory missing", func(t *testing.T) {
		h := newSwapHost(t)
		root := t.TempDir()
		named := filepath.Join(root, "batcave", "state")
		c := h.resolvable("GOTHAM_CORE_PATHS_STATE_DIR=" + named)
		_, _, err := ResolveStorageReadOnly(h.ctx, c)
		if err == nil || !strings.Contains(err.Error(), "no state directory exists ("+named) || !strings.Contains(err.Error(), "GOTHAM_CORE_PATHS_STATE_DIR") {
			t.Fatalf("a missing named state directory = %v; want a refusal naming it and the env", err)
		}
		if got := pathsUnder(t, root); len(got) != 1 {
			t.Fatalf("the refused resolve created %v", got[1:])
		}
	})

	t.Run("default missing, no directory beside the store", func(t *testing.T) {
		h := newSwapHost(t)
		root := t.TempDir()
		c := h.resolvable("GOTHAM_CORE_STORAGE_PATH=" + filepath.Join(root, "arkham", "main.pebble"))
		c.StateDirDefault = filepath.Join(root, "state")
		_, _, err := ResolveStorageReadOnly(h.ctx, c)
		if err == nil || !strings.Contains(err.Error(), "no state directory exists ("+c.StateDirDefault+", "+filepath.Join(root, "arkham")) {
			t.Fatalf("a missing default and store directory = %v; want a refusal naming both", err)
		}
		if got := pathsUnder(t, root); len(got) != 1 {
			t.Fatalf("the refused resolve created %v", got[1:])
		}
	})

	t.Run("default missing, beside the store without the swap lock", func(t *testing.T) {
		h := newSwapHost(t)
		root := t.TempDir()
		beside := filepath.Join(root, "arkham")
		if err := os.MkdirAll(beside, 0o700); err != nil {
			t.Fatal(err)
		}
		c := h.resolvable("GOTHAM_CORE_STORAGE_PATH=" + filepath.Join(beside, "main.pebble"))
		c.StateDirDefault = filepath.Join(root, "state")
		before := pathsUnder(t, root)
		_, _, err := ResolveStorageReadOnly(h.ctx, c)
		if err == nil || !strings.Contains(err.Error(), "holds no swap lock") {
			t.Fatalf("a fallback with no swap lock = %v; want a refusal", err)
		}
		if after := pathsUnder(t, root); !slices.Equal(before, after) {
			t.Fatalf("the refused resolve changed the tree:\nbefore %v\nafter  %v", before, after)
		}
		// The positive control: a command that writes falls back there
		// where it cannot create the default (one under a file).
		blocker := filepath.Join(t.TempDir(), "joker")
		if err := os.WriteFile(blocker, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		c.StateDirDefault = filepath.Join(blocker, "state")
		if _, state, err := ResolveStorage(h.ctx, c, ""); err != nil || state != beside {
			t.Fatalf("ResolveStorage = %q, %v; want the fallback %q", state, err, beside)
		}
	})

	t.Run("default missing, beside the store with the swap lock", func(t *testing.T) {
		h := newSwapHost(t)
		root := t.TempDir()
		beside := filepath.Join(root, "arkham")
		if err := os.MkdirAll(beside, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(storage.SwapLockPath(beside), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		c := h.resolvable("GOTHAM_CORE_STORAGE_PATH=" + filepath.Join(beside, "main.pebble"))
		c.StateDirDefault = filepath.Join(root, "state")
		before := pathsUnder(t, root)
		if _, state, err := ResolveStorageReadOnly(h.ctx, c); err != nil || state != beside {
			t.Fatalf("ResolveStorageReadOnly = %q, %v; want the fallback %q, which holds the swap lock", state, err, beside)
		}
		if after := pathsUnder(t, root); !slices.Equal(before, after) {
			t.Fatalf("the resolve changed the tree:\nbefore %v\nafter  %v", before, after)
		}
	})
}

// TestLookupStorage_CreatesNothingAndAddsNoRefusal: the lookup an app makes to
// name the store (books' OfflineStorePath, for config check too) creates no
// candidate. Over an existing state directory it names what ResolveStorage
// names; a missing named directory is an error with nothing created; and a
// fallback beside the store without a swap lock is named, not refused (the
// lookup only names a path; the command's own resolve decides).
func TestLookupStorage_CreatesNothingAndAddsNoRefusal(t *testing.T) {
	t.Run("existing state directory", func(t *testing.T) {
		h := newSwapHost(t)
		if err := os.MkdirAll(h.state, 0o700); err != nil {
			t.Fatal(err)
		}
		c := h.resolvable()
		before := pathsUnder(t, filepath.Dir(h.state))
		db, state, err := LookupStorage(h.ctx, c)
		wdb, wstate, werr := ResolveStorage(h.ctx, c, "")
		if err != nil || werr != nil || db != wdb || state != wstate {
			t.Fatalf("LookupStorage = %q, %q, %v; ResolveStorage = %q, %q, %v", db, state, err, wdb, wstate, werr)
		}
		if after := pathsUnder(t, filepath.Dir(h.state)); !slices.Equal(before, after) {
			t.Fatalf("the lookup changed the tree:\nbefore %v\nafter  %v", before, after)
		}
	})

	t.Run("named state directory missing", func(t *testing.T) {
		h := newSwapHost(t)
		root := t.TempDir()
		c := h.resolvable("GOTHAM_CORE_PATHS_STATE_DIR=" + filepath.Join(root, "batcave", "state"))
		if _, _, err := LookupStorage(h.ctx, c); err == nil {
			t.Fatal("a missing named state directory resolved")
		}
		if got := pathsUnder(t, root); len(got) != 1 {
			t.Fatalf("the lookup created %v", got[1:])
		}
	})

	t.Run("default missing, beside the store without the swap lock", func(t *testing.T) {
		h := newSwapHost(t)
		root := t.TempDir()
		beside := filepath.Join(root, "arkham")
		if err := os.MkdirAll(beside, 0o700); err != nil {
			t.Fatal(err)
		}
		c := h.resolvable("GOTHAM_CORE_STORAGE_PATH=" + filepath.Join(beside, "main.pebble"))
		c.StateDirDefault = filepath.Join(root, "state")
		before := pathsUnder(t, root)
		if _, state, err := LookupStorage(h.ctx, c); err != nil || state != beside {
			t.Fatalf("LookupStorage = %q, %v; want the fallback %q named", state, err, beside)
		}
		if after := pathsUnder(t, root); !slices.Equal(before, after) {
			t.Fatalf("the lookup changed the tree:\nbefore %v\nafter  %v", before, after)
		}
	})
}

// TestResolveStorage_FallbackWarningNamesOnlyAnAttemptedCreate: the warning
// "the default state directory cannot be created" is a claim that a create was
// tried. A resolve that creates (ResolveStorage) falls back from a default it
// could not create and says so; a read-only one and a lookup tried nothing, so
// they fall back from a default that is absent, silently, and the one that
// refuses (no swap lock beside the store) never reaches the warning.
func TestResolveStorage_FallbackWarningNamesOnlyAnAttemptedCreate(t *testing.T) {
	const warning = "cannot be created; keeping state files beside the database"
	resolvers := map[string]struct {
		run      func(h *swapHost, c Config) (string, error)
		warnsOn  bool
		lockOnly bool // the resolve falls back only where the swap lock is
	}{
		"create": {run: func(h *swapHost, c Config) (string, error) {
			_, state, err := ResolveStorage(h.ctx, c, "")
			return state, err
		}, warnsOn: true},
		"read-only": {run: func(h *swapHost, c Config) (string, error) {
			_, state, err := ResolveStorageReadOnly(h.ctx, c)
			return state, err
		}, lockOnly: true},
		"lookup": {run: func(h *swapHost, c Config) (string, error) {
			_, state, err := LookupStorage(h.ctx, c)
			return state, err
		}},
	}
	for name, r := range resolvers {
		t.Run(name, func(t *testing.T) {
			h := newSwapHost(t)
			root := t.TempDir()
			beside := filepath.Join(root, "arkham")
			if err := os.MkdirAll(beside, 0o700); err != nil {
				t.Fatal(err)
			}
			if r.lockOnly {
				if err := os.WriteFile(storage.SwapLockPath(beside), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			c := h.resolvable("GOTHAM_CORE_STORAGE_PATH=" + filepath.Join(beside, "main.pebble"))
			c.StateDirDefault = filepath.Join(root, "state") // absent; creatable by a resolve that creates
			if name == "create" {
				blocker := filepath.Join(root, "joker")
				if err := os.WriteFile(blocker, nil, 0o600); err != nil {
					t.Fatal(err)
				}
				c.StateDirDefault = filepath.Join(blocker, "state") // under a file: cannot be created
			}
			var out bytes.Buffer
			c.Logger, c.LogOutput = nil, &out
			state, err := r.run(h, c)
			if err != nil || state != beside {
				t.Fatalf("%s resolve = %q, %v; want the fallback %q", name, state, err, beside)
			}
			if got := strings.Contains(out.String(), warning); got != r.warnsOn {
				t.Fatalf("%s resolve logged the could-not-create warning = %v, want %v; log %q", name, got, r.warnsOn, out.String())
			}
		})
	}
}

// TestResolveStorageReadOnly_NamesADefaultItCouldNotLookAt: a default that is
// not absent but cannot be looked at (under a file: ENOTDIR; in a directory
// this user cannot search: EACCES), with the fallback beside the store absent,
// is refused with the default's own error. The refusal used to list only the
// absent candidate, so the one that explained why the default was passed over
// was dropped, and "start the service once" read as the cure.
func TestResolveStorageReadOnly_NamesADefaultItCouldNotLookAt(t *testing.T) {
	cases := map[string]struct {
		setup func(t *testing.T, root string) string // the default's path
		want  string
	}{
		"under a file": {
			setup: func(t *testing.T, root string) string {
				blocker := filepath.Join(root, "joker")
				if err := os.WriteFile(blocker, nil, 0o600); err != nil {
					t.Fatal(err)
				}
				return filepath.Join(blocker, "state")
			},
			want: "not a directory",
		},
		"in a directory it cannot search": {
			setup: func(t *testing.T, root string) string {
				if os.Geteuid() == 0 {
					t.Skip("root searches any directory")
				}
				locked := filepath.Join(root, "asylum")
				if err := os.Mkdir(locked, 0o000); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
				return filepath.Join(locked, "state")
			},
			want: "permission denied",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := newSwapHost(t)
			root := t.TempDir()
			c := h.resolvable("GOTHAM_CORE_STORAGE_PATH=" + filepath.Join(root, "arkham", "main.pebble")) // arkham: absent
			c.StateDirDefault = tc.setup(t, root)
			_, _, err := ResolveStorageReadOnly(h.ctx, c)
			if err == nil || !strings.Contains(err.Error(), "no state directory exists") {
				t.Fatalf("ResolveStorageReadOnly = %v; want the refusal", err)
			}
			if !strings.Contains(err.Error(), c.StateDirDefault) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("the refusal drops the default's own error (want %q and %q in it): %v", c.StateDirDefault, tc.want, err)
			}
		})
	}
}

// TestResolveStorageReadOnly_EveryNoStateDirRefusalIsErrNoStateDir: a caller
// that reports a class (diagnostics user-state) tells "no state directory to
// read" from a damaged store by errors.Is(err, storage.ErrNoStateDir). All
// three refusals carry it: a missing named directory, a missing default with
// no directory beside the store, and a fallback beside the store with no swap
// lock. The last also keeps the lookup error it rests on. A resolve that
// refuses for another reason (a relative core.storage.path) does not carry it.
func TestResolveStorageReadOnly_EveryNoStateDirRefusalIsErrNoStateDir(t *testing.T) {
	h := newSwapHost(t)
	root := t.TempDir()

	named := h.resolvable("GOTHAM_CORE_PATHS_STATE_DIR=" + filepath.Join(root, "batcave", "state"))
	_, _, err := ResolveStorageReadOnly(h.ctx, named)
	if !errors.Is(err, storage.ErrNoStateDir) {
		t.Errorf("a missing named state directory = %v; want storage.ErrNoStateDir", err)
	}

	missing := h.resolvable("GOTHAM_CORE_STORAGE_PATH=" + filepath.Join(root, "arkham", "main.pebble"))
	missing.StateDirDefault = filepath.Join(root, "state")
	_, _, err = ResolveStorageReadOnly(h.ctx, missing)
	if !errors.Is(err, storage.ErrNoStateDir) {
		t.Errorf("a missing default and store directory = %v; want storage.ErrNoStateDir", err)
	}

	beside := filepath.Join(root, "gotham")
	if err := os.MkdirAll(beside, 0o700); err != nil {
		t.Fatal(err)
	}
	noLock := h.resolvable("GOTHAM_CORE_STORAGE_PATH=" + filepath.Join(beside, "main.pebble"))
	noLock.StateDirDefault = filepath.Join(root, "state")
	_, _, err = ResolveStorageReadOnly(h.ctx, noLock)
	if !errors.Is(err, storage.ErrNoStateDir) || !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a fallback with no swap lock = %v; want storage.ErrNoStateDir wrapping the lock's not-exist", err)
	}

	if err := os.MkdirAll(h.state, 0o700); err != nil {
		t.Fatal(err)
	}
	relative := h.resolvable("GOTHAM_CORE_STORAGE_PATH=relative/main.pebble")
	if _, _, err = ResolveStorageReadOnly(h.ctx, relative); err == nil || errors.Is(err, storage.ErrNoStateDir) {
		t.Errorf("a relative core.storage.path = %v; want a refusal that is not ErrNoStateDir", err)
	}
}
