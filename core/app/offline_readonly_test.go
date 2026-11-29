// file: core/app/offline_readonly_test.go
// version: 1.0.0
// guid: 6de3b8db-02df-42e6-88f8-dd6428525468
// last-edited: 2026-11-28

package app

import (
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/falkcorp/mediacore/internal/bootseam"
	"github.com/falkcorp/mediacore/storage"
)

// openRow is one command (and verb) of offlineOpenBaseline.
type openRow struct {
	name     string
	args     []string
	owners   []string
	readOnly bool
}

// noOpen is a baseline row's owners for a command that resolves no store.
var noOpen []string

// rwOpen is the owner a read-write openKernelOffline or openBlockers passes.
const rwOpen = "a read-write offline open"

// offlineOpenBaseline is every offline command's open mode as the build this
// field was added on (2a605e27f) opens it: the owners it passes
// kernel.ResolveStorage, in order ("" = a read-only open, a name = an open
// that writes the store or the state directory, none = it resolves no store),
// for arguments that reach the open. Command.ReadOnly declares; it must not
// change a row. A row changes only with a PR that means to change that
// command's open, and says so.
var offlineOpenBaseline = []openRow{
	{"storage prune-checkpoints", nil, []string{"storage prune-checkpoints"}, false},
	{"storage restore-offline", []string{"--checkpoint", "20260101T000000Z-batcave"}, []string{"storage restore-offline"}, false},
	{"storage reset", []string{"--confirm", "not-RESET"}, []string{"storage reset"}, false},
	{"secrets export-keyring", []string{"--out", "{dir}/keyring.json"}, []string{"secrets export-keyring"}, false},
	{"secrets rotate-derive", nil, []string{"secrets rotate-derive"}, false},
	{"secrets set-install-id", []string{"--install-id", "install-arkham-asylum"}, []string{"secrets set-install-id"}, false},
	{"config check", nil, noOpen, true},
	// A dry run checks no owner, but it writes a scratch store in the
	// checkpoint area: it is not read-only.
	{"storage migrate", []string{"--dry-run"}, []string{""}, false},
	{"storage quarantine list", nil, []string{""}, true},
	{"storage quarantine export", []string{"--out", "{dir}/quarantine.json"}, []string{""}, true},
	{"storage quarantine purge", []string{"--step", "no-such-step", "--confirm"}, []string{rwOpen}, false},
	{"storage cutover-blockers", []string{"list"}, []string{""}, true},
	{"storage cutover-blockers", []string{"fix", "case:file/002", "--from", "{dir}/rows.json"}, []string{rwOpen}, false},
	{"storage cutover-blockers", []string{"delete", "case:file/002", "--confirm"}, []string{rwOpen}, false},
	{"updater fetch-release", []string{"--version", "v1.2.3", "--out", "{dir}/abo"}, noOpen, false},
	{"users reset-password", []string{"tim.drake"}, []string{rwOpen}, false},
	// list reads, but the identity open it runs under is read-write
	// (kernel.JournalQueueList opens OpenOffline(ctx, c, false)).
	{"storage journal-queue", []string{"list"}, []string{rwOpen}, false},
	{"storage journal-queue", []string{"clear", "1", "--confirm"}, []string{rwOpen}, false},
}

// TestOfflineCommands_ReadOnlyDeclaresTheOpenModeAndChangesNone: pin (a) of
// Command.ReadOnly. Each command, run over a served store with the arguments
// of its row, resolves the store with the owners the baseline lists, so no
// command's open mode moved; and ReadOnly(args) is the row's: true only where
// every resolve was read-only (or there was none). Every command has a row.
func TestOfflineCommands_ReadOnlyDeclaresTheOpenModeAndChangesNone(t *testing.T) {
	opts := offlineOpts(t)
	keeper := blockersKeeper(storage.ClaimReadWrite)
	served(t, opts, keeper)
	cmds := OfflineCommands(opts, keeper)
	for _, c := range cmds {
		if !slices.ContainsFunc(offlineOpenBaseline, func(r openRow) bool { return r.name == c.Name }) {
			t.Errorf("%q has no row in offlineOpenBaseline: add its open mode at this build", c.Name)
		}
	}
	for _, row := range offlineOpenBaseline {
		t.Run(row.name+" "+strings.Join(row.args, " "), func(t *testing.T) {
			dir := t.TempDir()
			// fix's --from file, read before the open: one row for the key.
			rows, err := json.Marshal([]blockersRow{{Key: hex.EncodeToString([]byte("case:file/002")), Value: []byte(blockerHealed)}})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "rows.json"), rows, 0o600); err != nil {
				t.Fatal(err)
			}
			args := make([]string, len(row.args))
			for i, a := range row.args {
				args[i] = strings.ReplaceAll(a, "{dir}", dir)
			}
			var got []string
			ctx := bootseam.With(t.Context(), &bootseam.Seams{OfflineResolve: func(owner string) { got = append(got, owner) }})
			c := command(t, cmds, row.name)
			err = c.Run(ctx, args, io.Discard)
			t.Logf("%s %v -> owners %q, err=%v", row.name, args, got, err)
			if !slices.Equal(got, row.owners) {
				t.Errorf("%s %v resolved the store with owners %q, baseline %q: an open mode changed", row.name, args, got, row.owners)
			}
			declared := c.ReadOnly != nil && c.ReadOnly(args)
			if declared != row.readOnly {
				t.Errorf("%s %v: ReadOnly = %t, baseline %t", row.name, args, declared, row.readOnly)
			}
			if declared && slices.ContainsFunc(got, func(o string) bool { return o != "" }) {
				t.Errorf("%s %v is declared read-only but resolved the store for writing: %q", row.name, args, got)
			}
		})
	}
}
