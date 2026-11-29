// file: cmd/dedup_bench_readonly_init_test.go
// version: 1.0.0
// guid: 9e4b27d1-5c80-4a36-b7f2-0d1a6c3e8f59
// last-edited: 2026-11-29

//go:build bench

package cmd

import "testing"

// TestDedupBench_RootInitMakesNoDirectoryOnlyForTheLocalStore: dedup-bench
// opens the local store read-only, so the root's app init makes no directory
// for it. With --server it opens no local store and keeps the init it always
// had, and its subcommands (check, status, pass2, crossval) keep it too: only
// the command itself registered. The dedup-bench files build with -tags bench,
// so this cell does too (the default cmd tests cannot see the command).
func TestDedupBench_RootInitMakesNoDirectoryOnlyForTheLocalStore(t *testing.T) {
	orig := benchServerURL
	t.Cleanup(func() { benchServerURL = orig })

	benchServerURL = ""
	if !appInitReadOnly(dedupBenchCmd) {
		t.Error("dedup-bench over the local store gets a creating app init")
	}
	benchServerURL = "gotham-city-server"
	if appInitReadOnly(dedupBenchCmd) {
		t.Error("dedup-bench --server (no local store) lost the app init it always had")
	}
	benchServerURL = ""
	for _, sub := range dedupBenchCmd.Commands() {
		if appInitReadOnly(sub) {
			t.Errorf("dedup-bench %s is registered read-only, and nothing here shows it only reads", sub.Name())
		}
	}
}
