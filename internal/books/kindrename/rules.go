// file: internal/books/kindrename/rules.go
// guid: 7c41e8a2-5d0b-4936-a8f3-2e9d6b1c0f74

// Package kindrename is the kind-rename map of the R2 tasks cutover
// (05-tasks §5T.8.2): HEAD's stored vocabulary (operation definition IDs,
// scheduler task names) to the task kinds the native task engine registers.
// M4 (internal/books/cutover/m4) applies it once to every stored reference,
// and so does the activity-feed rewrite beside it. It is books code; core
// holds none of it (03 R1(c)).
//
// The map is generated (map_gen.go) from HEAD's op-ID ledger, the booted
// registry's alias table, opscatalog.Tombstones and the scheduler's
// taskV2DefIDs, all frozen under ./testdata at the F5-18 flip, by the
// program in ./gen (go generate); this file holds
// everything the generator and the step share by hand: the rules'
// constants, the one table the generator cannot derive (the T4 core kinds),
// the run-level rules, and the lookups. The package imports core and the
// standard library only, so it is a layer-0 leaf.
//
//go:generate go run ./gen/cmd
package kindrename

import (
	"maps"
	"slices"
	"sync"

	"errors"
	"fmt"

	"github.com/falkcorp/mediacore/tasks"
)

// Rule is the rule of 05-tasks §5T.8.2 that decided a target (first match
// wins).
type Rule uint8

// The rules, numbered as the spec numbers them.
const (
	// RuleCore: a HEAD def ID in the T4 table maps to a core kind.
	RuleCore Rule = 1 + iota
	// RuleRepairs: repairs.plan and repairs.apply map to
	// books.repairs.<fixer_id>, a run-level rule (MarkerRepairsPlan,
	// MarkerRepairsApply).
	RuleRepairs
	// RuleAlias: a FormerIDs alias maps where its canonical ID maps.
	RuleAlias
	// RuleBooks: every other registered HEAD def ID <id> maps to books.<id>.
	RuleBooks
	// RuleRetired: a tombstoned ID, the IDs the flip deletes and any other
	// well-formed ID found in a store map to books.retired.<id>: history
	// only, never registered.
	RuleRetired
)

func (r Rule) String() string {
	switch r {
	case RuleCore:
		return "1 (core kind)"
	case RuleRepairs:
		return "2 (repairs)"
	case RuleAlias:
		return "3 (alias)"
	case RuleBooks:
		return "4 (books kind)"
	case RuleRetired:
		return "5 (retired)"
	default:
		return fmt.Sprintf("rule(%d)", uint8(r))
	}
}

// Marker says that an entry's Kind is not the whole answer: a run of the ID had
// its kind decided by its own params. The jobs cutover applied these rules to
// the stored runs (v0.235.0); the map keeps the markers as its record of them.
type Marker uint8

const (
	// MarkerNone: the entry's Kind is the answer.
	MarkerNone Marker = iota
	// MarkerRepairsPlan: books.repairs.<fixer_id> from the run's fixer_id,
	// run as ModePreview.
	MarkerRepairsPlan
	// MarkerRepairsApply: books.repairs.<fixer_id> from the run's fixer_id,
	// run as ModeLive with PlanRef the plan run its plan_op_id names.
	MarkerRepairsApply
	// MarkerLibraryScan: books.library.scan-full for a run whose params are
	// the full sweep's, books.library.scan otherwise.
	MarkerLibraryScan
)

// Target is what a HEAD def ID maps to.
type Target struct {
	// Kind is the kind the ID maps to; empty when Marker is a repairs marker
	// (the fixer ID names it per run) and the scan's non-full kind for
	// MarkerLibraryScan (a full sweep's run became FullSweepKind).
	Kind tasks.Kind
	// Rule is the rule that produced the entry. An alias entry is RuleAlias
	// with the Kind and Marker of the ID it aliases.
	Rule   Rule
	Marker Marker
}

// The kinds and IDs the rules and the run-level rules name.
const (
	// RepairsPlanID and RepairsApplyID are HEAD's two repairs definitions,
	// replaced by one books.repairs.<fixer_id> kind per fixer (rule 2).
	RepairsPlanID  = "repairs.plan"
	RepairsApplyID = "repairs.apply"

	// RepairsKindPrefix is the kind namespace of the fixers; the fixer ID
	// follows it.
	RepairsKindPrefix = "books.repairs."

	// LibraryScanID is the one HEAD def ID whose runs split (rule 4).
	LibraryScanID = "library.scan"
	// ScanKind and FullSweepKind are the two kinds a library.scan run maps
	// to; one schedule stands per kind (05-tasks §5T.8.2).
	ScanKind      tasks.Kind = "books.library.scan"
	FullSweepKind tasks.Kind = "books.library.scan-full"

	// RetiredKindPrefix is the namespace of history-only kinds (rule 5).
	RetiredKindPrefix = "books.retired."

	// FullSweepTask is the scheduler task whose def ID is library.scan but
	// whose clock belongs to the full sweep's kind.
	FullSweepTask = "library_scan_full"
	// BatchPollerTask is the inline scheduler task with no def ID; its clock
	// is core.ai.batch-poll's.
	BatchPollerTask = "batch_poller"
	// TranscodeTask fires nothing; its clock is dropped.
	TranscodeTask = "transcode"

	// BatchPollKind is core.ai.batch-poll, the kind that takes
	// batch_poller's clock (05-tasks §5T.8.2).
	BatchPollKind tasks.Kind = "core.ai.batch-poll"
)

// CoreKinds is the T4 table (05-tasks §5T.8.2, "HEAD's generic ops: which
// become core kinds"): the HEAD def IDs that become core kinds, rule 1. It is
// the one input the generator cannot derive, so it is written here, and the
// generator reads it from here.
//
// The returned map is a copy.
func CoreKinds() map[string]tasks.Kind {
	return map[string]tasks.Kind{
		"maintenance.db-optimize":     "core.storage.compact",
		"maintenance.db-census-exact": "core.storage.census",
		"maintenance.purge-old-logs":  "core.log.journal.prune",
		"maintenance.throttle-reset":  "core.integrations.release-holds",
		"diagnostics.export":          "core.diagnostics.export",
		"maintenance.window":          "core.window.nightly",
	}
}

// FlipRetired lists the registered HEAD def IDs the tasks flip deletes
// outright: they map by rule 5 although a registry still reports them
// (05-tasks §5T.8.2 rule 5).
func FlipRetired() []string {
	return []string{
		"operations.backfill-legacy-status",
		"itunes.heal", "itunes.import", "itunes.playlist-import", "itunes.position-sync", "itunes.regroup",
		"maintenance.backfill-itunes-positions", "maintenance.recompute-itunes-paths",
		"maintenance.relink-missing-to-itunes", "maintenance.relink-report",
	}
}

// ErrInvalidKind is wrapped by every refusal of rule 6: the ID or the param
// that names the kind fails the kind grammar, so the run is quarantined.
var ErrInvalidKind = errors.New("kindrename: not a valid kind")

// Lookup returns the generated entry for a HEAD def ID. ok is false for an ID
// the ledger and the registry never knew; Resolve applies rules 5 and 6 to it.
func Lookup(defID string) (Target, bool) {
	t, ok := defTargets[defID]
	return t, ok
}

// Spellings returns every name a job's records may carry: its kind first, then the
// HEAD def IDs that became it, sorted. name is any one of them. ok is false for a
// name that is no job's, and for a repairs ID, whose kind each run names.
func Spellings(name string) (names []string, ok bool) {
	kind := tasks.Kind(name)
	if t, known := defTargets[name]; known {
		kind = t.Kind
	}
	ids := formerIDs()[kind]
	if kind == "" || len(ids) == 0 {
		return nil, false
	}
	return append([]string{string(kind)}, ids...), true
}

// formerIDs is defTargets by kind.
var formerIDs = sync.OnceValue(func() map[tasks.Kind][]string {
	out := make(map[tasks.Kind][]string, len(defTargets))
	for _, id := range slices.Sorted(maps.Keys(defTargets)) {
		out[defTargets[id].Kind] = append(out[defTargets[id].Kind], id)
	}
	return out
})

// RetiredKind is rule 5's kind for a HEAD def ID: books.retired.<id>, or an
// error wrapping ErrInvalidKind when the result fails the kind grammar.
func RetiredKind(defID string) (tasks.Kind, error) {
	k, err := tasks.ParseKind(RetiredKindPrefix + defID)
	if err != nil {
		return "", fmt.Errorf("%w: def ID %q: %v", ErrInvalidKind, defID, err)
	}
	return k, nil
}

// SchedulerTarget is where a scheduler task name's clock goes.
type SchedulerTarget struct {
	// Kind is the kind the task fires; empty when Dropped.
	Kind tasks.Kind
	// Dropped: the task fires nothing (transcode), so its clock is dropped.
	Dropped bool
}

// SchedulerKindForTest maps a scheduler task name through taskV2DefIDs, then
// rule 1 or 4, with the exceptions of 05-tasks §5T.8.2: batch_poller to
// core.ai.batch-poll, transcode dropped, library_scan_full to
// books.library.scan-full. ok is false for a name the scheduler never had.
//
// Test-only since the cutover's scheduler-clock carry was deleted behind the
// R3 floor: the schedule and journal-prune parity tests are its only readers.
func SchedulerKindForTest(task string) (SchedulerTarget, bool) {
	t, ok := schedulerTargets[task]
	return t, ok
}
