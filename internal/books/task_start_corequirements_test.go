// file: internal/books/task_start_corequirements_test.go
// guid: 8f4a2c61-3b7e-4d19-a5c8-2e6f0d9b7a34

package books

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/books/aicall"
	"github.com/falkcorp/audiobook-organizer/internal/books/cutover/kindrename"
	"github.com/falkcorp/audiobook-organizer/internal/books/searchindex"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/mediacore/app"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var updateStartFloors = flag.Bool("update-start-floors", false, "rewrite the books rows of task_start_corequirements.go from HEAD's oracle")

// headSchedulerTasks are HEAD's scheduler task names (internal/scheduler/tasks.go
// at HEAD): each was startable by a settings.manage holder through POST
// /api/v1/tasks/:name/run, the one settings-only start HEAD had.
var headSchedulerTasks = []string{
	"library_scan", "library_scan_full", "library_organize", "library_size_refresh", "transcode", "dedup_refresh",
	"label_refinement", "dedup_llm_review", "series_prune", "series_normalize", "asin_backfill", "candidate_fetch",
	"identification_advance", "collections_refresh", "catalog_harvest", "acoustid_backfill", "temp_file_cleanup",
	"transcode_temp_cleanup", "trash_cleanup", "reports_prune", "metadata_upgrade", "author_split_scan", "db_optimize",
	"acoustid_online_lookup", "cleanup_old_backups", "purge_deleted", "tombstone_cleanup", "file_integrity_check",
	"orphan_book_files_cleanup", "resolve_production_authors", "metadata_refresh", "reconcile_scan", "ai_dedup_batch",
	"batch_poller", "purge_old_logs", "cleanup_activity_log", "nightly_activity_compaction", "ai_journal_prune",
}

// droppedArmKinds are the kinds whose settings-only start arm the owner dropped
// (ruling on items 20/24, 2026-11-28: "require both"). They do not keep HEAD's
// settings-only start, so their row never takes reasonSettingsRoute.
var droppedArmKinds = []tasks.Kind{
	"books.library.organize", "books.library.scan", "books.library.scan-full", "books.reconcile.scan",
	"books.collections.refresh-relative-dynamic", "books.dedup.series-normalize", "books.dedup.author-scan",
	"books.dedup.series-prune", "books.metadata.candidate-fetch", "books.library.folder-auto-scan",
}

// batchChildKinds are the native-only batch children: their floor is their
// parent's (design 8, group B).
var batchChildKinds = []tasks.Kind{
	"books.maintenance.extract-wav-clips.batch", "books.maintenance.transcribe-file-intros.batch",
	"books.maintenance.intro-migrate-single-file.batch",
}

// escalatedEnqueuePairs are declared parent -> child pairs whose child floor the
// parent's Start and floor do not literally cover (ruling D1, variant (i)): a
// person who starts the parent without books:scan has the child refused, where
// HEAD ran no per-child check. Per the design such a pair is escalated, never
// fixed by flooring the parent (and these parents are scheduled, so they cannot
// carry a floor). A scheduled run of the parent is unaffected (child: origin).
var escalatedEnqueuePairs = []string{
	"books.dedup.label-refinement -> books.dedup.calibrate-composite",
	"books.dedup.label-refinement -> books.dedup.rebuild-gold-labels",
}

// headDefsAfterR0 are HEAD defs that came in from main after the R0 oracle was
// recorded (rbacreach/verdicts.json), with the permissions their defs declared
// (none declared reads as settings.manage, the registry's default). HEAD's v2
// start served them like every other def, asking scan.trigger on top, so they
// count as HEAD-started. The oracle cannot be re-recorded: the maintenance
// plugin's HEAD defs left production at F5-18 step 4c.
var headDefsAfterR0 = map[string][]string{
	"maintenance.chapters-verify":           {"settings.manage"},
	"maintenance.name-identifiers-backfill": {"settings.manage"},
}

// headDefPermissions reads HEAD's def permissions from the R0 oracle: every HEAD
// def its v2 start route served (which asked scan.trigger on top of them).
func headDefPermissions(t *testing.T) map[string][]string {
	t.Helper()
	raw, err := os.ReadFile("rbacreach/verdicts.json")
	require.NoError(t, err)
	var v struct {
		Tasks []struct {
			ID          string   `json:"id"`
			Permissions []string `json:"permissions"`
		} `json:"tasks"`
	}
	require.NoError(t, json.Unmarshal(raw, &v))
	require.NotEmpty(t, v.Tasks)
	out := make(map[string][]string, len(v.Tasks)+len(headDefsAfterR0))
	for _, d := range v.Tasks {
		out[d.ID] = d.Permissions
	}
	for id, perms := range headDefsAfterR0 {
		_, recorded := out[id]
		require.False(t, recorded, "%s is in the R0 oracle now; drop it from headDefsAfterR0", id)
		out[id] = perms
	}
	return out
}

type derivedRow struct {
	need   []rbac.Permission
	reason string // the reason constant's name when need is empty
}

// deriveBooksRows is the rule of design 8 over today's registered kinds:
//
//   - user-merge: None (owner route);
//   - a Repairs kind: books:edit unless Start names it (HEAD's lane asked it);
//   - a batch child: books:scan (its parent's floor);
//   - Start names books:scan: None (a floor adds nothing);
//   - no HEAD def or scheduler task: None (no HEAD start to keep);
//   - a HEAD scheduler task, settings arm not dropped: None (ruling D3);
//   - a Schedule: None, residue flagged (P7 row 11);
//   - otherwise HEAD's v2 start asked scan.trigger: books:scan.
func deriveBooksRows(t *testing.T) map[tasks.Kind]derivedRow {
	t.Helper()
	perms := headDefPermissions(t)
	headStarted := map[tasks.Kind]bool{}
	for id := range perms {
		if tg, ok := kindrename.Lookup(id); ok && tg.Kind != "" {
			headStarted[tg.Kind] = true
		}
	}
	settingsArm := map[tasks.Kind]bool{}
	for _, name := range headSchedulerTasks {
		st, ok := kindrename.SchedulerKind(name)
		require.True(t, ok, "scheduler task %s", name)
		if !st.Dropped {
			settingsArm[st.Kind] = true
		}
	}
	defs, err := bookTaskLists(listsFixture(t))
	require.NoError(t, err)
	out := make(map[tasks.Kind]derivedRow, len(defs))
	for _, d := range defs {
		k, c := d.Kind(), tasks.CommonOf(d)
		start := c.Perms.Start.Permissions()
		has := func(p rbac.Permission) bool {
			return c.Perms.Start.Kind() == rbac.KindAllOf && slices.Contains(start, p)
		}
		var r derivedRow
		switch {
		case k == "books.maintenance.user-merge":
			r.reason = "reasonOwnerRoute"
		case strings.HasPrefix(string(k), "books.repairs."):
			if has("books:edit") {
				r.reason = "reasonStartCarriesHEAD"
			} else {
				r.need = []rbac.Permission{"books:edit"}
			}
		case slices.Contains(batchChildKinds, k):
			r.need = []rbac.Permission{"books:scan"}
		case has("books:scan"):
			r.reason = "reasonStartCarriesScan"
		case !headStarted[k] && !settingsArm[k]:
			r.reason = "reasonNoHEADStart"
		case settingsArm[k] && !slices.Contains(droppedArmKinds, k):
			r.reason = "reasonSettingsRoute"
		case c.Schedule != nil && slices.Contains(droppedArmKinds, k):
			r.reason = "reasonDroppedArmScheduled"
		case c.Schedule != nil:
			r.reason = "reasonScheduledResidueBooks"
		default:
			r.need = []rbac.Permission{"books:scan"}
		}
		out[k] = r
	}
	return out
}

func floorName(need rbac.Requirement) string {
	switch need.String() {
	case floorScan.String():
		return "floorScan"
	case floorEdit.String():
		return "floorEdit"
	case floorScanSettings.String():
		return "floorScanSettings"
	}
	return need.String()
}

// TestTaskStartCoRequirements_DerivedFromHEAD (C20, C19d): every books row is
// what HEAD's oracle and today's definitions derive, and the table names every
// ledger kind once. With -update-start-floors it rewrites the books rows.
func TestTaskStartCoRequirements_DerivedFromHEAD(t *testing.T) {
	want := deriveBooksRows(t)
	if *updateStartFloors {
		writeBooksRows(t, want)
		t.Skip("task_start_corequirements.go rewritten; run the test again without -update-start-floors")
	}
	got := map[tasks.Kind]tasks.StartCoRequirement{}
	for _, r := range booksStartCoRequirements {
		_, dup := got[r.Kind]
		require.False(t, dup, "%s has two rows", r.Kind)
		got[r.Kind] = r
	}
	var ledger []tasks.Kind
	for k := range want {
		ledger = append(ledger, k)
	}
	assert.ElementsMatch(t, taskLedgerKinds, ledger, "the definitions are not the ledger")
	for k, w := range want {
		g, ok := got[k]
		if !assert.True(t, ok, "%s has no row", k) {
			continue
		}
		if len(w.need) > 0 {
			assert.Equal(t, rbac.AllOf(w.need...).String(), g.Need.String(), "%s: floor", k)
			continue
		}
		assert.True(t, g.Need.IsZero(), "%s: want None (%s), got floor %s", k, w.reason, g.Need)
		assert.NotEmpty(t, g.None, "%s: None needs its reason", k)
	}
	for k := range got {
		_, ok := want[k]
		assert.True(t, ok, "row for %s, which books does not register", k)
	}
}

// writeBooksRows rewrites the books rows of task_start_corequirements.go.
func writeBooksRows(t *testing.T, rows map[tasks.Kind]derivedRow) {
	t.Helper()
	const path = "task_start_corequirements.go"
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	const open = "var booksStartCoRequirements = []tasks.StartCoRequirement{\n"
	i := strings.Index(string(raw), open)
	require.GreaterOrEqual(t, i, 0)
	j := strings.Index(string(raw[i:]), "\n}\n")
	require.GreaterOrEqual(t, j, 0)
	kinds := make([]string, 0, len(rows))
	for k := range rows {
		kinds = append(kinds, string(k))
	}
	sort.Strings(kinds)
	var b strings.Builder
	for _, k := range kinds {
		r := rows[tasks.Kind(k)]
		if len(r.need) > 0 {
			fmt.Fprintf(&b, "\t{Kind: %q, Need: %s},\n", k, floorName(rbac.AllOf(r.need...)))
		} else {
			fmt.Fprintf(&b, "\t{Kind: %q, None: %s},\n", k, r.reason)
		}
	}
	out := string(raw[:i+len(open)]) + strings.TrimSuffix(b.String(), "\n") + string(raw[i+j:])
	require.NoError(t, os.WriteFile(path, []byte(out), 0o644))
}

// TestTaskStartCoRequirements_CoreRows (design 8, ruling D2): the seven core
// kinds have a row each; census and release-holds are floored on books:scan and
// books:settings.manage; the rest are None.
func TestTaskStartCoRequirements_CoreRows(t *testing.T) {
	got := map[tasks.Kind]tasks.StartCoRequirement{}
	for _, r := range coreStartCoRequirements {
		got[r.Kind] = r
	}
	assert.ElementsMatch(t, app.CoreTaskKinds(), coRowKinds(got), "the core rows are not app.CoreTaskKinds")
	for _, k := range []tasks.Kind{"core.storage.census", "core.integrations.release-holds"} {
		assert.Equal(t, floorScanSettings.String(), got[k].Need.String(), "%s", k)
	}
	for k, r := range got {
		if k != "core.storage.census" && k != "core.integrations.release-holds" {
			assert.True(t, r.Need.IsZero(), "%s: want None", k)
		}
	}
}

func coRowKinds(m map[tasks.Kind]tasks.StartCoRequirement) []tasks.Kind {
	out := make([]tasks.Kind, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// TestTaskStartCoRequirements_PassesP7 (C21): the table books.Options sets, with
// the flip on, passes core's own validator over the registered definitions and
// the books catalog: every row a known kind, no floor on a scheduled kind, every
// scope declared, every registered kind covered.
func TestTaskStartCoRequirements_PassesP7(t *testing.T) {
	defs, err := bookTaskLists(listsFixture(t))
	require.NoError(t, err)
	known := map[tasks.Kind]bool{}
	scheduled := map[tasks.Kind]bool{}
	var registered []tasks.Kind
	for _, k := range app.CoreTaskKinds() {
		known[k] = true
	}
	for _, d := range defs {
		known[d.Kind()] = true
		registered = append(registered, d.Kind())
		if tasks.CommonOf(d).Schedule != nil {
			scheduled[d.Kind()] = true
		}
	}
	// The derived indexes' build kinds: the kernel registers them from
	// Registrar.DerivedIndex (derived_flip.go), not from Registrar.Tasks, and
	// the manifest's TaskLedger names them.
	for _, k := range searchindex.BuildKinds() {
		known[k] = true
		registered = append(registered, k)
	}
	// The AI batch apply kinds: Register registers them only when the kernel
	// hands a router (ai_flip.go), which this definition list is built without;
	// the manifest's TaskLedger names them.
	for _, k := range aicall.BatchApplyKinds() {
		known[k] = true
		registered = append(registered, k)
	}
	cat, err := rbac.NewCatalog(append(rbac.CoreScopes(), flipOn().Manifest().Permissions...)...)
	require.NoError(t, err)
	errs := tasks.CheckStartCoRequirements(taskStartCoRequirements(),
		func(k tasks.Kind) bool { return known[k] }, registered,
		func(k tasks.Kind) bool { return scheduled[k] }, cat)
	assert.Empty(t, errs)
}

// TestTaskStartCoRequirements_EnqueuePairsCovered (C12b): every declared
// parent -> child pair whose child is floored is covered by the parent's AllOf
// Start and floor, except the escalated pairs, which are listed so a new one
// fails here.
func TestTaskStartCoRequirements_EnqueuePairsCovered(t *testing.T) {
	defs, err := bookTaskLists(listsFixture(t))
	require.NoError(t, err)
	floors := map[tasks.Kind]rbac.Requirement{}
	for _, r := range taskStartCoRequirements() {
		if !r.Need.IsZero() {
			floors[r.Kind] = r.Need
		}
	}
	var uncovered []string
	for _, d := range defs {
		c := tasks.CommonOf(d)
		var cover []rbac.Permission
		if c.Perms.Start.Kind() == rbac.KindAllOf {
			cover = append(cover, c.Perms.Start.Permissions()...)
		}
		cover = append(cover, floors[d.Kind()].Permissions()...)
		for _, child := range c.Enqueues {
			for _, p := range floors[child].Permissions() {
				if !slices.Contains(cover, p) {
					uncovered = append(uncovered, string(d.Kind())+" -> "+string(child))
					break
				}
			}
		}
	}
	sort.Strings(uncovered)
	assert.Equal(t, escalatedEnqueuePairs, uncovered, "a declared child's floor is not covered by its parent: escalate it, never floor the parent")
}

// TestTaskStartCoRequirements_DroppedArmKinds (design 8, ruling on items
// 20/24): a dropped-arm kind is never None on a settings Start, and never
// floored on books:scan over a settings Start. The scheduled ones whose Start
// does not yet carry the scan arm are listed as residue for F5-18 (their Start
// is F5-18's to change); a new one fails here.
func TestTaskStartCoRequirements_DroppedArmKinds(t *testing.T) {
	defs, err := bookTaskLists(listsFixture(t))
	require.NoError(t, err)
	rows := map[tasks.Kind]tasks.StartCoRequirement{}
	for _, r := range booksStartCoRequirements {
		rows[r.Kind] = r
	}
	settings := rbac.Permission("books:settings.manage")
	var residue []string
	for _, d := range defs {
		k, c := d.Kind(), tasks.CommonOf(d)
		if !slices.Contains(droppedArmKinds, k) {
			continue
		}
		start := c.Perms.Start.Permissions()
		assert.False(t, slices.Contains(start, settings) && rows[k].Need.IsZero(), "%s: settings Start with None widens against the ruling", k)
		assert.False(t, slices.Contains(start, settings) && !rows[k].Need.IsZero(), "%s: settings Start with a scan floor narrows HEAD's scan-only holder", k)
		if !slices.Contains(start, "books:scan") && rows[k].Need.IsZero() {
			residue = append(residue, string(k))
		}
	}
	sort.Strings(residue)
	assert.Empty(t, residue, "dropped-arm kinds whose Start lacks the scan arm and that cannot be floored (Schedule): list them in taskkit.ScanStartKinds")
}

// TestTaskStartCoRequirements_ScanStartKindsAreTheScheduledResidue: the kinds
// whose Start carries books:scan itself (taskkit.ScanStartKinds) are exactly the
// rows the floor cannot reach because they declare a Schedule
// (reasonScheduledResidueBooks, reasonDroppedArmScheduled), and each built
// one's Start names books:scan.
func TestTaskStartCoRequirements_ScanStartKindsAreTheScheduledResidue(t *testing.T) {
	var rows []string
	for _, r := range booksStartCoRequirements {
		if r.None == reasonScheduledResidueBooks || r.None == reasonDroppedArmScheduled {
			rows = append(rows, string(r.Kind))
		}
	}
	var listed []string
	for _, k := range taskkit.ScanStartKinds {
		listed = append(listed, string(k))
	}
	sort.Strings(rows)
	sort.Strings(listed)
	require.Equal(t, rows, listed, "taskkit.ScanStartKinds and the table's scheduled-residue rows")
	defs, err := bookTaskLists(listsFixture(t))
	require.NoError(t, err)
	seen := 0
	for _, d := range defs {
		if !slices.Contains(taskkit.ScanStartKinds, d.Kind()) {
			continue
		}
		seen++
		assert.Contains(t, tasks.CommonOf(d).Perms.Start.Permissions(), taskkit.ScanScope, "%s: Start", d.Kind())
	}
	assert.Equal(t, len(taskkit.ScanStartKinds), seen, "every listed kind is built")
}
