// file: internal/books/kindrename/map_test.go
// guid: 2f9d5b30-71e8-4a6c-8c03-b4e1d7a95c28

package kindrename_test

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/books/kindrename"
	"github.com/falkcorp/audiobook-organizer/internal/books/kindrename/gen"
	"github.com/falkcorp/mediacore/tasks"
)

func root(t testing.TB) string {
	t.Helper()
	cwd, err := os.Getwd() // not runtime.Caller: CI builds with -trimpath
	if err != nil {
		t.Fatal(err)
	}
	r, err := gen.FindRoot(cwd)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// TestKindRenameMap_UpToDate: map_gen.go is what a fresh run of the generator
// writes (the brief's `go generate` then `git diff --exit-code`, as a test).
func TestKindRenameMap_UpToDate(t *testing.T) {
	r := root(t)
	want, err := gen.Generate(r)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(r, filepath.FromSlash(gen.OutputPath)))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s is stale: run go generate ./internal/books/kindrename/", gen.OutputPath)
	}
}

// TestKindRenameMap_CoversEveryInput: every ledger ID, registered ID, alias
// and tombstone has an entry, so no HEAD ID falls through to rule 5 by
// accident. (F5-18's TestKindRenameMapCoversLedger adds the check against the
// registered kinds, which exist only on the flip build.)
func TestKindRenameMap_CoversEveryInput(t *testing.T) {
	in, err := gen.ReadInputs(root(t))
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	ids = append(ids, in.Ledger...)
	ids = append(ids, in.Registered...)
	ids = append(ids, in.Tombstones...)
	for a := range in.Aliases {
		ids = append(ids, a)
	}
	if len(ids) < 200 {
		t.Fatalf("read only %d IDs: the inputs did not load", len(ids))
	}
	for _, id := range ids {
		tg, ok := kindrename.Lookup(id)
		if !ok {
			t.Errorf("%q has no entry", id)
			continue
		}
		if tg.Kind == "" && tg.Marker != kindrename.MarkerRepairsPlan && tg.Marker != kindrename.MarkerRepairsApply {
			t.Errorf("%q maps to no kind", id)
		}
		if tg.Kind != "" {
			if _, err := tasks.ParseKind(string(tg.Kind)); err != nil {
				t.Errorf("%q maps to %q, which fails the kind grammar: %v", id, tg.Kind, err)
			}
		}
	}
}

// TestKindRenameMap_RulesTable: one case per rule 1-5, over Lookup.
func TestKindRenameMap_RulesTable(t *testing.T) {
	for _, tc := range []struct {
		defID string
		rule  kindrename.Rule
		want  tasks.Kind
	}{
		// Rule 1: the T4 table, every row.
		{"maintenance.db-optimize", kindrename.RuleCore, "core.storage.compact"},
		{"maintenance.db-census-exact", kindrename.RuleCore, "core.storage.census"},
		{"maintenance.purge-old-logs", kindrename.RuleCore, "core.log.journal.prune"},
		{"maintenance.throttle-reset", kindrename.RuleCore, "core.integrations.release-holds"},
		{"diagnostics.export", kindrename.RuleCore, "core.diagnostics.export"},
		{"maintenance.window", kindrename.RuleCore, "core.window.nightly"},
		// Rule 2: the fixer names the kind, so the entry has none.
		{"repairs.plan", kindrename.RuleRepairs, ""},
		{"repairs.apply", kindrename.RuleRepairs, ""},
		// Rule 3: an alias goes where its canonical ID goes (a core kind, a books kind).
		{"scheduler.db-optimize", kindrename.RuleAlias, "core.storage.compact"},
		{"maintenance.dedup-llm-review", kindrename.RuleAlias, "books.dedup.llm-review"},
		// Rule 4: every other registered ID; the wrapped maintenance IDs included.
		{"acoustid.backfill", kindrename.RuleBooks, "books.acoustid.backfill"},
		{"maintenance.external-id-backfill", kindrename.RuleBooks, "books.maintenance.external-id-backfill"},
		{"maintenance.retention-and-hygiene", kindrename.RuleBooks, "books.maintenance.retention-and-hygiene"},
		{"library.scan", kindrename.RuleBooks, "books.library.scan"},
		// Rule 5: tombstoned, or deleted by the flip.
		{"maintenance.itunes-heal", kindrename.RuleRetired, "books.retired.itunes.heal"},
		{"itunes.import", kindrename.RuleRetired, "books.retired.itunes.import"},
		{"maintenance.batch-poller", kindrename.RuleRetired, "books.retired.maintenance.batch-poller"},
		{"operations.backfill-legacy-status", kindrename.RuleRetired, "books.retired.operations.backfill-legacy-status"},
	} {
		tg, ok := kindrename.Lookup(tc.defID)
		if !ok || tg.Rule != tc.rule || tg.Kind != tc.want {
			t.Errorf("Lookup(%q) = %+v, %v; want kind %q by rule %v", tc.defID, tg, ok, tc.want, tc.rule)
		}
	}
	if tg, ok := kindrename.Lookup("gotham.signal-test"); ok {
		t.Errorf("Lookup of an ID HEAD never had = %+v", tg)
	}
}

// TestRetiredKind_RefusesABadID: an ID outside the kind grammar gets no kind.
func TestRetiredKind_RefusesABadID(t *testing.T) {
	for _, id := range []string{"Maintenance.Job", "maint:job", "", "a..b"} {
		if k, err := kindrename.RetiredKind(id); !errors.Is(err, kindrename.ErrInvalidKind) {
			t.Errorf("RetiredKind(%q) = %q, %v; want ErrInvalidKind", id, k, err)
		}
	}
}

// TestKindRenameMap_SchedulerNames: the scheduler-name rule (taskV2DefIDs,
// then rule 1 or 4) with its three exceptions.
func TestKindRenameMap_SchedulerNames(t *testing.T) {
	for _, tc := range []struct {
		task    string
		want    tasks.Kind
		dropped bool
	}{
		{task: "library_scan", want: "books.library.scan"},
		{task: "library_scan_full", want: "books.library.scan-full"}, // taskV2DefIDs says library.scan
		{task: "db_optimize", want: "core.storage.compact"},          // rule 1
		{task: "purge_old_logs", want: "core.log.journal.prune"},     // rule 1
		{task: "temp_file_cleanup", want: "books.maintenance.temp-file-cleanup"},
		{task: "dedup_refresh", want: "books.dedup.author-scan"},
		{task: "batch_poller", want: "core.ai.batch-poll"},
		{task: "transcode", dropped: true},
	} {
		got, ok := kindrename.SchedulerKindForTest(tc.task)
		if !ok {
			t.Errorf("SchedulerKindForTest(%q): unknown", tc.task)
			continue
		}
		if got.Kind != tc.want || got.Dropped != tc.dropped {
			t.Errorf("SchedulerKindForTest(%q) = %+v, want kind %q dropped %v", tc.task, got, tc.want, tc.dropped)
		}
	}
	if _, ok := kindrename.SchedulerKindForTest("gotham_task"); ok {
		t.Error("SchedulerKindForTest of a name the scheduler never had reported ok")
	}
}

// TestKindRenameMap_RuleTallies pins the map's size and its per-rule tally,
// the figures the PR description reports, so a change to the inputs that moves
// them is reviewed on purpose.
func TestKindRenameMap_RuleTallies(t *testing.T) {
	in, err := gen.ReadInputs(root(t))
	if err != nil {
		t.Fatal(err)
	}
	tb, err := gen.Build(in)
	if err != nil {
		t.Fatal(err)
	}
	tally := map[kindrename.Rule]int{}
	for _, tg := range tb.Defs {
		tally[tg.Rule]++
	}
	want := map[kindrename.Rule]int{
		kindrename.RuleCore: 6, kindrename.RuleRepairs: 2, kindrename.RuleAlias: 16, kindrename.RuleBooks: 220, kindrename.RuleRetired: 29,
	}
	for r, n := range want {
		if tally[r] != n {
			t.Errorf("rule %v: %d entries, want %d", r, tally[r], n)
		}
	}
	if len(tb.Defs) != 273 {
		t.Errorf("%d entries, want 273 (the ledger's lines)", len(tb.Defs))
	}
}
