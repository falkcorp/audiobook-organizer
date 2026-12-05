// file: cmd/diagnostics_readonly_state_dir_test.go
// version: 1.0.0
// guid: 2c1f6b0e-8a47-4d35-9e12-5b7d03c9a6f4
// last-edited: 2026-11-29

package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// resetCommandFlags puts every local flag of c back to its default after the
// test: cobra keeps a flag's value across Execute calls on the same command,
// so a --raw one test passed would reach the next test's run.
func resetCommandFlags(t *testing.T, c *cobra.Command) {
	t.Helper()
	t.Cleanup(func() {
		c.Flags().VisitAll(func(f *pflag.Flag) {
			if f.Changed {
				_ = f.Value.Set(f.DefValue)
				f.Changed = false
			}
		})
	})
}

// TestDiagnosticsReadCommands_MissingStateDirRefusesAndCreatesNothing: the
// ABO CLI commands that only read the store (diagnostics user-state,
// diagnostics query with and without --raw, and a reserved-prefs listing;
// query also serves dedup-bench's open through openCLIStore) resolve
// read-only, as core's offline commands do: pointed at a state directory that
// does not exist (ABO_CORE_PATHS_STATE_DIR naming one), they refuse and create
// nothing: not the state directory, not anything beside the store, and not the
// ./playlists the root's app init made in the working directory for every
// command before it learned which ones only read. The cell over
// app.OfflineCommands cannot cover them: they are not in that list.
//
// The killed shapes: a command resolving in create mode (offlineOptions(false)
// / openOfflineStore(false) for user-state and query, refuseBusySwapSlot(false)
// for query --raw and the listing), and the root's init in create mode.
//
// user-state prints a class, never error text (a store error can name a key),
// so its refusal is the class no_state_dir; the others print the error.
//
// The control is a reserved-prefs write (--set with a malformed value, which
// is refused after the paths resolve and before it touches the store): it
// still creates the state directory and ./playlists, so the change reaches the
// read-only runs only.
func TestDiagnosticsReadCommands_MissingStateDirRefusesAndCreatesNothing(t *testing.T) {
	flipState, flipDB := flippedStore(t)
	cases := []struct {
		name string
		args []string
		want string // in the output (user-state) or the error
	}{
		{"user-state", []string{"diagnostics", "user-state"}, `"users_strict_err":"no_state_dir"`},
		{"query", []string{"diagnostics", "query"}, "no state directory exists"},
		{"query --raw", []string{"diagnostics", "query", "--raw"}, "no state directory exists"},
		{"reserved-prefs listing", []string{"diagnostics", "reserved-prefs"}, "no state directory exists"},
	}
	type result struct {
		out                  string
		err                  error
		missing, cwd         string // the state directory named, the working directory
		parentBefore, parent string // the store's parent directory, before and after
	}
	run := func(t *testing.T, args []string) result {
		t.Helper()
		_, db := cloneFlippedStore(t, flipState, flipDB)
		for _, c := range []*cobra.Command{userStateCmd, queryCmd, reservedPrefsCmd} {
			resetCommandFlags(t, c)
		}
		r := result{missing: filepath.Join(t.TempDir(), "batcave", "state")}
		t.Setenv(config.SecureStateDirEnv, r.missing)
		config.ResetStateDirForTest()
		r.parentBefore = dirState(t, filepath.Dir(db))
		// The root's init works in the working directory: keep it out of the
		// package directory, and where the test can look.
		r.cwd = t.TempDir()
		t.Chdir(r.cwd)
		r.out, r.err = offlineRun(t, db, args...)
		r.parent = dirState(t, filepath.Dir(db))
		return r
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := run(t, tc.args)
			t.Logf("%v with the state directory missing -> err=%v\n%s", tc.args, r.err, r.out)
			if r.err == nil {
				t.Fatalf("%v with the state directory missing succeeded, want the refusal\n%s", tc.args, r.out)
			}
			if !strings.Contains(r.out+r.err.Error(), tc.want) {
				t.Errorf("%v with the state directory missing = %v / %q; want %q", tc.args, r.err, r.out, tc.want)
			}
			if _, serr := os.Lstat(filepath.Dir(r.missing)); !os.IsNotExist(serr) {
				t.Errorf("%v created %s (or under it): %v", tc.args, filepath.Dir(r.missing), serr)
			}
			if _, serr := os.Lstat(filepath.Join(r.cwd, "playlists")); !os.IsNotExist(serr) {
				t.Errorf("%v created ./playlists in the working directory: %v", tc.args, serr)
			}
			if r.parent != r.parentBefore {
				t.Errorf("%v changed the store's parent: before %s, after %s", tc.args, r.parentBefore, r.parent)
			}
		})
	}
	t.Run("control: a reserved-prefs write still creates both", func(t *testing.T) {
		r := run(t, []string{"diagnostics", "reserved-prefs", "--set", "db_version=x"})
		t.Logf("reserved-prefs --set db_version=x -> err=%v\n%s", r.err, r.out)
		if r.err == nil || !strings.Contains(r.err.Error(), "--set wants KEY=N") {
			t.Fatalf("the control did not reach the malformed-value refusal: %v\n%s", r.err, r.out)
		}
		if _, serr := os.Stat(r.missing); serr != nil {
			t.Errorf("a write resolves in create mode, so it makes the state directory %s: %v", r.missing, serr)
		}
		if _, serr := os.Stat(filepath.Join(r.cwd, "playlists")); serr != nil {
			t.Errorf("a write keeps the root's init, which makes ./playlists: %v", serr)
		}
	})
}

// TestDiagnosticsReadCommands_MissingDatabaseDirFailsAndCreatesNothing: the
// root's app init created the --db directory for every command; a command that
// only reads the store now names a missing one and creates nothing (the
// offline commands' behaviour, TestReadOnlyOfflineCommand_MissingDatabaseDirFailsAndCreatesNothing),
// while a write command keeps getting it created.
func TestDiagnosticsReadCommands_MissingDatabaseDirFailsAndCreatesNothing(t *testing.T) {
	flipState, flipDB := flippedStore(t)
	for _, tc := range []struct {
		name    string
		args    []string
		created bool
	}{
		{"query", []string{"diagnostics", "query"}, false},
		{"user-state", []string{"diagnostics", "user-state"}, false},
		{"query --raw", []string{"diagnostics", "query", "--raw"}, false},
		{"cleanup-invalid, which writes", []string{"diagnostics", "cleanup-invalid", "--dry-run"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cloneFlippedStore(t, flipState, flipDB)
			for _, c := range []*cobra.Command{userStateCmd, queryCmd, cleanupCmd} {
				resetCommandFlags(t, c)
			}
			missing := filepath.Join(t.TempDir(), "arkham", "books.pebble")
			t.Chdir(t.TempDir())
			out, err := offlineRun(t, missing, tc.args...)
			t.Logf("%v on a missing database directory -> err=%v\n%s", tc.args, err, out)
			_, serr := os.Stat(filepath.Dir(missing))
			if tc.created {
				if serr != nil {
					t.Errorf("a command that writes no longer gets its database directory created: %v", serr)
				}
				return
			}
			if err == nil {
				t.Errorf("%v on a missing database directory succeeded", tc.args)
			} else if !strings.Contains(out+err.Error(), "the database directory "+filepath.Dir(missing)+" does not exist") {
				t.Errorf("%v on a missing database directory = %v; want it named as missing", tc.args, err)
			}
			if !os.IsNotExist(serr) {
				t.Errorf("%v created %s: %v", tc.args, filepath.Dir(missing), serr)
			}
		})
	}
}
