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
// ABO CLI commands that only read the store (diagnostics user-state and
// diagnostics query, which also serves dedup-bench's open through the same
// openCLIStore) resolve read-only, as core's offline commands do: pointed at
// a state directory that does not exist (ABO_CORE_PATHS_STATE_DIR naming one),
// they refuse and create nothing, not the state directory, not anything
// beside the store. The cmd cell over app.OfflineCommands cannot cover them:
// they are not in that list. The killed shape: either one resolving in create
// mode (offlineOptions(false) / openOfflineStore(false)), which makes the
// state directory the refusal is for.
//
// user-state prints a class, never error text (a store error can name a
// key), so its refusal is the class no_state_dir; query prints the error.
func TestDiagnosticsReadCommands_MissingStateDirRefusesAndCreatesNothing(t *testing.T) {
	flipState, flipDB := flippedStore(t)
	cases := []struct {
		name string
		args []string
		cmd  *cobra.Command
		want string // in the output (user-state) or the error (query)
	}{
		{"user-state", []string{"diagnostics", "user-state"}, userStateCmd, `"users_strict_err":"no_state_dir"`},
		{"query", []string{"diagnostics", "query"}, queryCmd, "no state directory exists"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, db := cloneFlippedStore(t, flipState, flipDB)
			resetCommandFlags(t, tc.cmd)
			missing := filepath.Join(t.TempDir(), "batcave", "state")
			t.Setenv(config.SecureStateDirEnv, missing)
			config.ResetStateDirForTest()
			before := dirState(t, filepath.Dir(db))
			// The root's init creates ./playlists in the working directory:
			// keep it out of the package directory.
			t.Chdir(t.TempDir())

			out, err := offlineRun(t, db, tc.args...)
			t.Logf("%v with the state directory missing -> err=%v\n%s", tc.args, err, out)
			if err == nil {
				t.Fatalf("%v with the state directory missing succeeded, want the refusal\n%s", tc.args, out)
			}
			if !strings.Contains(out+err.Error(), tc.want) {
				t.Errorf("%v with the state directory missing = %v / %q; want %q", tc.args, err, out, tc.want)
			}
			if _, serr := os.Lstat(filepath.Dir(missing)); !os.IsNotExist(serr) {
				t.Errorf("%v created %s (or under it): %v", tc.args, filepath.Dir(missing), serr)
			}
			if after := dirState(t, filepath.Dir(db)); after != before {
				t.Errorf("%v changed the store's parent: before %s, after %s", tc.args, before, after)
			}
		})
	}
}
