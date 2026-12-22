// file: internal/books/shaped_r2_scale_test.go
// guid: 2e6a40b9-7d13-4c85-b9f0-d58c14a7e362

package books

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/mediacore/storage/keys"
)

// The scale invariants of the R2-shaped store, and the cell that proves they can
// fail. They are what makes the boot-time number of TestProductionShapedStoreR2_BootTime
// mean something: a generator that dropped a family, left an index pointing at
// nothing, or a boot that pruned rows would shorten the boot and pass the time
// budget with it.
//
//   - counts: every P1 family and every c/tasks/ family holds the key count
//     generator_report.json says the generator wrote, and core holds the API
//     keys the identity stage reports;
//   - references: every activity index row names an entry that exists, every
//     per-run c/tasks/ row (pages, checkpoints, rows, marks, indexes, queue)
//     names a run that exists, every API key has its hash and per-user index
//     rows and every index row has its key;
//   - boot: a composed boot of a copy of the store and a clean stop (the boot-time
//     test's own boot) removes no watched key and adds none, so every family's key
//     count and every ID, the API keys' among them, is the same after the boot as
//     before; a watched family outside shapedR2BootWritten is byte-identical, read
//     as a stream. Watched is every P1 family plus core's identity rows (c/auth/)
//     and core's tasks keyspace (c/tasks/, where M4 put the operations).
//   - stage: the identity stage (the upgrade boot) checks itself the same way
//     (shapedR2StageFindings, run by TestShapedR2Identity_Mint against a
//     hard-linked copy taken before it boots): it removes and changes nothing
//     watched, and adds only its minted keys and the families
//     shapedR2StageAppended names. So the migrations the upgrade boot runs
//     cannot rewrite the generated store unseen.
//
// The cell (TestShapedR2Generator_Cell, gated on R2STORE_SHAPED_GENERATOR_CELL
// as the R0 job's cell is) runs the generator at a tenth of the P1 counts through
// all of that, then breaks one thing at a time in a copy and requires the
// invariants to report it.

const (
	shapedR2CellEnv   = "R2STORE_SHAPED_GENERATOR_CELL"
	shapedR2CellScale = 0.1
)

// shapedR2BootMay is what a boot may do to a watched family besides append to it:
// change up to Changed values, remove up to Removed keys (Changed and Removed of
// shapedR2Unbounded: any number). Every other watched family is byte-identical and
// loses nothing across a boot.
type shapedR2BootMay struct {
	Changed, Removed int64
	Why              string
}

const shapedR2Unbounded = 1 << 62

// shapedR2InFlightRuns is the runs the fixture was frozen with unfinished (M4
// imported its in-flight operations interrupted, and its plan runs wait on a
// decision): the first boot's resume sweep (core/internal/executor resume.go
// resumeSweep) moves each, which rewrites its record and moves its state index
// row. The tasks stage clones terminal runs only, so a boot of a grown store
// touches no more runs than these.
const shapedR2InFlightRuns = 10

var shapedR2BootWritten = map[string]shapedR2BootMay{
	"setting:":          {Changed: 2, Why: "config_blob is pointed at the copy by the harness (shapedRepointRoot); one more setting a boot writes"},
	"c/tasks/run":       {Changed: shapedR2InFlightRuns, Why: "the resume sweep moves each unfinished fixture run"},
	"c/tasks/ix/state":  {Removed: shapedR2InFlightRuns, Why: "the state index row of each run the resume sweep moves"},
	"c/tasks/def":       {Changed: shapedR2Unbounded, Why: "the kernel rewrites a kind's definition snapshot whose stored bytes differ from the build's (core/kernel tasks.go upsertDefinitions)"},
	"c/tasks/standdown": {Removed: 1, Why: "the stand-down marker the fixture holds, consulted and cleared by the resume sweep"},
	"c/tasks/debounce":  {Removed: shapedR2Unbounded, Why: "debounceReload flushes the held arrivals the store carries (core/internal/executor/debounce.go): the flush deletes each kind's rows in the batch that inserts its run; which rows a boot gets to flush before it stops depends on the window and the wall clock"},
	"c/tasks/sched":     {Changed: shapedR2Unbounded, Why: "the scheduler advances the clock of each kind that falls due during the boot (core/tasks native.go nativeClocks.Advance); which kinds are due depends on the wall clock"},
}

// shapedR2BootAppended are the families a boot may add keys to, and only add:
// the activity families and core's run families. A composed boot starts the
// kinds that are due at start (books' on-start schedules: a fixture boot started
// 3, among them books.maintenance.activity-filter-index-backfill), and each run
// writes its record, indexes, queue entry, events and log, and the activity
// entries and index rows that describe it; the resume sweep appends an event
// and a state index row to each unfinished fixture run, and a checkpoint to a
// run it restarts from zero (core.zero). A boot never removes a key of a watched
// family, in these or any other, and it adds at most shapedR2BootAppendCap keys
// to any one of them, whatever the family held.
var shapedR2BootAppended = map[string]string{
	"act:change:": "activity entries for the boot's runs",
	"act:debug:":  "activity entries for the boot's runs",
	"act:info:":   "activity entries for the boot's runs",
	"act:lvl:":    "index of the activity entries",
	"act:op:":     "index of the activity entries",
	"act:src:":    "index of the activity entries",
	"act:typ:":    "index of the activity entries",

	"c/tasks/run":       "the boot's runs",
	"c/tasks/q":         "queue entries of the boot's runs and the resumed ones",
	"c/tasks/ix/kind":   "kind index of the boot's runs",
	"c/tasks/ix/state":  "state index of the boot's runs and the resumed ones",
	"c/tasks/ix/done":   "done index of the boot's runs and the resumed ones",
	"c/tasks/page/evt":  "events of the boot's runs and the resumed ones",
	"c/tasks/page/log":  "log lines of the boot's runs",
	"c/tasks/page/item": "item outcomes of the boot's runs",
	"c/tasks/ckpt":      "checkpoints of the boot's runs, and core.zero of a run resumed from zero",
	"c/tasks/def":       "definition snapshots of kinds the fixture's build did not register",
	"c/tasks/subjix":    "the marker that the rows-by-subject index is complete, set once by the rebuild a boot runs on a store written before that index (core/internal/taskstore SubjDoneKey)",
	"c/tasks/sched":     "the first clock of a scheduled kind that falls due during the boot and had none",
	"c/tasks/debounce":  "a debounced arrival (books.dedup.check-book for a book a boot or resumed run wrote) that the boot stopped before its window flushed; the rows are durable and the next boot's debounceReload flushes them (core/internal/executor/debounce.go)",
}

// shapedR2BootAppendCap is the most keys a boot may add to one appended family.
// It is absolute, not a share of what the family held: what a boot appends is
// the handful of operations due at start and their activity entries, which does
// not grow with the store, and a share would let a boot add millions of
// opv2:log: rows (10% of 43.7M) unnoticed. At scale 1 (CI run 46192951886) each
// boot added 57-58 opv2:log: keys and at most 176 to any family (act:lvl:,
// act:src:, act:typ:, one per activity entry); the cap is about ten times that.
// A boot that appends more is doing work the gate should look at.
const shapedR2BootAppendCap = 2000

// shapedR2Watched is what the boot invariant covers: every P1 family, core's
// identity records (users, API keys with their indexes, external identities, the
// invite allow-list) and core's tasks keyspace (shapedR2TaskFamily). The rest of
// c/ is core's own bookkeeping, which a boot rewrites freely (it rotates the
// one-time bootstrap token, for one) and the scale gate has no business pinning.
var shapedR2IdentityPrefixes = []string{
	"c/auth/apikey\x00\x01", "c/auth/user\x00\x01", "c/auth/identity\x00\x01", "c/auth/inviteallow\x00\x01",
}

// shapedR2P1Prefixes are the P1 family prefixes, longest first for classification.
func shapedR2P1Prefixes(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile(shapedR2P1Counts)
	require.NoError(t, err)
	var doc struct {
		Families []struct {
			Prefix string `json:"prefix"`
		} `json:"families"`
	}
	require.NoError(t, json.Unmarshal(raw, &doc))
	var out []string
	for _, f := range doc.Families {
		out = append(out, f.Prefix)
	}
	sort.Slice(out, func(i, j int) bool { return len(out[i]) > len(out[j]) || len(out[i]) == len(out[j]) && out[i] < out[j] })
	return out
}

// shapedR2TasksPrefix is core's tasks keyspace, where M4 put HEAD's operations.
const shapedR2TasksPrefix = "c/tasks/"

// shapedR2TaskFamily names the c/tasks/ family of a key: its first segment, and
// for the index and page families the second (c/tasks/ix/kind,
// c/tasks/page/log); "" outside c/tasks/. It is the row writer's taskFamily
// (scripts/r2corpus/shapedr2/tasks.go, a main package this one cannot import),
// whose report names the families the same way.
func shapedR2TaskFamily(k []byte) string {
	if !bytes.HasPrefix(k, []byte(shapedR2TasksPrefix)) {
		return ""
	}
	segs, err := keys.Split(k[len(shapedR2TasksPrefix):])
	if err != nil || len(segs) == 0 {
		return ""
	}
	f := shapedR2TasksPrefix + string(segs[0])
	switch string(segs[0]) {
	case "ix":
		if len(segs) > 1 {
			f += "/" + string(segs[1])
		}
	case "page":
		if len(segs) > 2 {
			f += "/" + string(segs[2])
		}
	}
	return f
}

// shapedR2TaskRunOf is the run a per-run c/tasks/ key belongs to (its record,
// pages, checkpoints, chunks, rows, marks, strikes, indexes and queue entry);
// "" for any other key.
func shapedR2TaskRunOf(k []byte) string {
	if !bytes.HasPrefix(k, []byte(shapedR2TasksPrefix)) {
		return ""
	}
	segs, err := keys.Split(k[len(shapedR2TasksPrefix):])
	if err != nil || len(segs) < 2 {
		return ""
	}
	switch string(segs[0]) {
	case "run", "page", "ckpt", "chunk", "row", "mark", "strike":
		return string(segs[1])
	case "ix", "q":
		return string(segs[len(segs)-1])
	}
	return ""
}

func shapedR2FamilyOf(prefixes []string, k []byte) string {
	for _, p := range prefixes {
		if bytes.HasPrefix(k, []byte(p)) {
			return p
		}
	}
	return ""
}

// shapedR2Walk streams every row of the store under dir (read-only), in key order.
func shapedR2Walk(t *testing.T, dir string, fn func(k, v []byte)) {
	t.Helper()
	db, err := pebble.Open(r2StoreDB(dir), &pebble.Options{ReadOnly: true})
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	it, err := db.NewIter(nil)
	require.NoError(t, err)
	for ok := it.First(); ok; ok = it.Next() {
		fn(it.Key(), it.Value())
	}
	require.NoError(t, it.Error())
	require.NoError(t, it.Close())
}

// shapedR2EditRows opens the closed store under dir for writing and runs edit.
func shapedR2EditRows(t *testing.T, dir string, edit func(db *pebble.DB)) {
	t.Helper()
	db, err := pebble.Open(r2StoreDB(dir), &pebble.Options{FormatMajorVersion: database.PebbleFormatMajorVersion})
	require.NoError(t, err)
	edit(db)
	require.NoError(t, db.Close())
}

// shapedR2Findings collects violations, capped, with a count of the rest.
type shapedR2Findings struct {
	list []string
	more int
}

func (f *shapedR2Findings) add(format string, a ...any) {
	if len(f.list) >= 25 {
		f.more++
		return
	}
	f.list = append(f.list, fmt.Sprintf(format, a...))
}

func (f *shapedR2Findings) result() []string {
	if f.more > 0 {
		return append(f.list, fmt.Sprintf("... and %d more", f.more))
	}
	return f.list
}

// shapedR2Expect is what the generator says it wrote (counts only).
type shapedR2Expect struct {
	// Families is the key count per P1 family prefix and per c/tasks/ family.
	Families map[string]int64
	// APIKeys is the number of API keys core holds (the identity stage's count).
	APIKeys int
}

// shapedR2LoadExpect reads generator_report.json, fails unless it describes the
// plan at scale (shapedR2RequireReport), and returns the counts it claims.
func shapedR2LoadExpect(t *testing.T, path string, scale float64) shapedR2Expect {
	t.Helper()
	rep := shapedR2RequireReport(t, path, scale)
	e := shapedR2Expect{Families: map[string]int64{}, APIKeys: rep.Identity.Total}
	for _, f := range rep.Families {
		e.Families[f.Prefix] = f.Keys
	}
	for _, f := range rep.Tasks.Families {
		e.Families[f.Family] = f.Keys
	}
	require.NotZero(t, e.APIKeys, "%s has no identity stage count", path)
	return e
}

// shapedR2StaticFindings checks counts and references on the store at dir, in two
// streamed passes (the sets it holds are the run and activity-entry IDs, not the
// rows).
func shapedR2StaticFindings(t *testing.T, dir string, exp shapedR2Expect) []string {
	t.Helper()
	var fd shapedR2Findings
	prefixes := shapedR2P1Prefixes(t)

	counts := map[string]int64{}
	runs := map[string]bool{}
	entries := map[string]bool{}
	keyIDs := map[string]bool{}
	keyHash := map[string]string{} // id -> hash index key
	keyUser := map[string]string{} // id -> per-user index key
	idxHash := map[string]string{} // hash index key -> id
	idxUser := map[string]string{} // per-user index key -> id
	var apiKeys int
	shapedR2Walk(t, dir, func(k, v []byte) {
		if p := shapedR2FamilyOf(prefixes, k); p != "" {
			counts[p]++
		}
		if f := shapedR2TaskFamily(k); f != "" {
			counts[f]++
			if f == shapedR2TasksPrefix+"run" {
				runs[shapedR2TaskRunOf(k)] = true
			}
			return
		}
		switch {
		case bytes.HasPrefix(k, []byte("act:change:")), bytes.HasPrefix(k, []byte("act:debug:")), bytes.HasPrefix(k, []byte("act:info:")):
			entries[string(k)] = true
		case bytes.HasPrefix(k, []byte(shapedR2AuthKey)):
			rest := string(k[len(shapedR2AuthKey):])
			switch {
			case strings.HasPrefix(rest, "h\x00\x01"):
				idxHash[string(k)] = string(v)
			case strings.HasPrefix(rest, "u\x00\x01"):
				idxUser[string(k)] = rest
			default:
				id := strings.TrimSuffix(rest, "\x00\x01")
				keyIDs[id] = true
				apiKeys++
			}
		}
	})

	// Counts.
	for p, want := range exp.Families {
		if counts[p] != want {
			fd.add("family %s holds %d keys, the generator wrote %d", p, counts[p], want)
		}
	}
	if apiKeys != exp.APIKeys {
		fd.add("core holds %d API keys, the identity stage reports %d", apiKeys, exp.APIKeys)
	}

	// API keys and their indexes.
	for k, id := range idxHash {
		if !keyIDs[id] {
			fd.add("hash index %q names key %s, which does not exist", k, id)
		} else {
			keyHash[id] = k
		}
	}
	for k, rest := range idxUser {
		// u \0 \1 <user> \0 \1 <id> \0 \1
		parts := strings.Split(strings.TrimSuffix(rest, "\x00\x01"), "\x00\x01")
		if len(parts) != 3 || !keyIDs[parts[2]] {
			fd.add("per-user index %q names no key", k)
			continue
		}
		keyUser[parts[2]] = k
	}
	for id := range keyIDs {
		if keyHash[id] == "" {
			fd.add("API key %s has no hash index row", id)
		}
		if keyUser[id] == "" {
			fd.add("API key %s has no per-user index row", id)
		}
	}

	// References.
	shapedR2Walk(t, dir, func(k, v []byte) {
		switch {
		case bytes.HasPrefix(k, []byte("act:lvl:")), bytes.HasPrefix(k, []byte("act:op:")),
			bytes.HasPrefix(k, []byte("act:src:")), bytes.HasPrefix(k, []byte("act:typ:")):
			if !entries["act:"+string(v)] {
				fd.add("activity index row %q names entry %q, which does not exist", k, "act:"+string(v))
			}
		default:
			if id := shapedR2TaskRunOf(k); id != "" && !runs[id] {
				fd.add("%s row %q names run %s, which has no run record", shapedR2TaskFamily(k), k, id)
			}
		}
	})
	return fd.result()
}

// shapedR2AuthKey is the prefix of core's API-key rows.
const shapedR2AuthKey = "c/auth/apikey\x00\x01"

// shapedR2Tally is how many watched keys of one family a diff found, with the
// first as an example: a boot that rewrites 100k rows is one finding per family,
// not 100k lines.
type shapedR2Tally struct {
	n  int
	eg string
}

// shapedR2Diff is what changed between two stores in the watched keyspace, per
// family: keys removed, keys added, values changed, and the key count each
// family held before.
type shapedR2Diff struct {
	removed, added, changed map[string]*shapedR2Tally
	before                  map[string]int64
}

// shapedR2DiffStores streams the stores under before and after (both closed,
// opened read-only) in key order and returns what changed in the watched
// keyspace: every P1 family, core's identity records (shapedR2IdentityPrefixes)
// and core's tasks keyspace (shapedR2TaskFamily).
func shapedR2DiffStores(t *testing.T, before, after string) shapedR2Diff {
	t.Helper()
	prefixes := shapedR2P1Prefixes(t)
	watch := func(k []byte) (string, bool) {
		if p := shapedR2FamilyOf(prefixes, k); p != "" {
			return p, true
		}
		if f := shapedR2TaskFamily(k); f != "" {
			return f, true
		}
		for _, ip := range shapedR2IdentityPrefixes {
			if bytes.HasPrefix(k, []byte(ip)) {
				return ip, true
			}
		}
		return "", false
	}
	dbA, err := pebble.Open(r2StoreDB(before), &pebble.Options{ReadOnly: true})
	require.NoError(t, err)
	defer func() { require.NoError(t, dbA.Close()) }()
	dbB, err := pebble.Open(r2StoreDB(after), &pebble.Options{ReadOnly: true})
	require.NoError(t, err)
	defer func() { require.NoError(t, dbB.Close()) }()
	ia, err := dbA.NewIter(nil)
	require.NoError(t, err)
	ib, err := dbB.NewIter(nil)
	require.NoError(t, err)

	d := shapedR2Diff{
		removed: map[string]*shapedR2Tally{}, added: map[string]*shapedR2Tally{},
		changed: map[string]*shapedR2Tally{}, before: map[string]int64{},
	}
	note := func(m map[string]*shapedR2Tally, p string, k []byte) {
		if m[p] == nil {
			m[p] = &shapedR2Tally{eg: string(k)}
		}
		m[p].n++
	}
	oka, okb := ia.First(), ib.First()
	for oka || okb {
		var c int
		switch {
		case !okb:
			c = -1
		case !oka:
			c = 1
		default:
			c = bytes.Compare(ia.Key(), ib.Key())
		}
		switch {
		case c < 0:
			if p, ok := watch(ia.Key()); ok {
				d.before[p]++
				note(d.removed, p, ia.Key())
			}
			oka = ia.Next()
		case c > 0:
			if p, ok := watch(ib.Key()); ok {
				note(d.added, p, ib.Key())
			}
			okb = ib.Next()
		default:
			if p, ok := watch(ia.Key()); ok {
				d.before[p]++
				if !bytes.Equal(ia.Value(), ib.Value()) {
					note(d.changed, p, ia.Key())
				}
			}
			oka, okb = ia.Next(), ib.Next()
		}
	}
	require.NoError(t, ia.Error())
	require.NoError(t, ib.Error())
	require.NoError(t, ia.Close())
	require.NoError(t, ib.Close())
	return d
}

// shapedR2BootFindings boots a copy of the store at src the way the boot-time test
// does (the whole composed boot, then a clean stop) and reports every watched key
// that was removed or added, every family whose key count changed, and every value
// that changed outside shapedR2BootWritten.
func shapedR2BootFindings(t *testing.T, src string) []string {
	t.Helper()
	work := t.TempDir()
	shapedR2CopyStoreWritable(t, src, work)
	shapedRepointRoot(t, work)
	bootShapedR2Store(t, work, shapedR2DeployReadyWait(t))

	var fd shapedR2Findings
	d := shapedR2DiffStores(t, src, work)
	for p, tl := range d.removed {
		if may, ok := shapedR2BootWritten[p]; ok && int64(tl.n) <= may.Removed {
			t.Logf("boot removed %d keys of %s (%s)", tl.n, p, may.Why)
			continue
		}
		fd.add("the boot removed %d keys of family %s, e.g. %q", tl.n, p, tl.eg)
	}
	for p, tl := range d.added {
		if _, ok := shapedR2BootAppended[p]; !ok {
			fd.add("the boot added %d keys to family %s, which is not a boot-appended family, e.g. %q", tl.n, p, tl.eg)
		} else if tl.n > shapedR2BootAppendCap {
			fd.add("the boot added %d keys to family %s, which held %d (cap %d), e.g. %q", tl.n, p, d.before[p], shapedR2BootAppendCap, tl.eg)
		} else {
			t.Logf("boot appended %d keys to %s", tl.n, p)
		}
	}
	for p, tl := range d.changed {
		if may, ok := shapedR2BootWritten[p]; ok && int64(tl.n) <= may.Changed {
			t.Logf("boot rewrote %d values of %s (%s)", tl.n, p, may.Why)
			continue
		}
		fd.add("the boot changed %d values of family %s, e.g. %q", tl.n, p, tl.eg)
	}
	sort.Strings(fd.list)
	return fd.result()
}

// shapedR2StageAppended are the families the identity stage's upgrade boot may
// add keys to, and only add, by name. The stage builds the composition and runs
// books' boot repairs, but never runs it, so no run starts and no maintenance is
// due: what the build writes is one activity entry describing itself, with its
// index rows, and the definition snapshots of the kinds it registers that the
// fixture's build did not. Keys added anywhere else are a finding, apart
// from the API keys the stage mints (shapedR2StageMinted).
var shapedR2StageAppended = map[string]string{
	"act:debug:":  "the build's own activity entry",
	"act:lvl:":    "index of the build's activity entry",
	"act:src:":    "index of the build's activity entry",
	"act:typ:":    "index of the build's activity entry",
	"c/tasks/def": "definition snapshots of kinds the fixture's build did not register (core/kernel tasks.go upsertDefinitions)",

	"c/tasks/subjix": "the marker that the rows-by-subject index is complete, set once by the rebuild the upgrade boot runs (core/internal/taskstore SubjDoneKey)",
}

// shapedR2StageWritten is what the upgrade boot may do to a watched family
// besides append: change up to Changed values and remove up to Removed keys,
// each row citing the code that writes it. Every other watched family, books'
// and core's identity records alike, is byte-identical across the stage. A
// migration or repair the upgrade boot runs that rewrites or removes rows of a
// family not listed here, or more of them than listed, turns the stage red
// until a row is added here naming the code that does it: the store the second
// boot and the scale invariants see is then still known to be the generated
// one, changed only where the upgrade says.
var shapedR2StageWritten = map[string]shapedR2BootMay{
	"c/tasks/def": {Changed: shapedR2Unbounded, Why: "the kernel rewrites a kind's definition snapshot whose stored bytes differ from the build's (core/kernel tasks.go upsertDefinitions)"},
}

// shapedR2StageAppendCap is the most keys the stage may add to one appended
// family. At scale 1 and 0.1 the build added one entry and one row to each
// index; the driver's own fold allows 100 (gen_r2_shaped_store.py
// STAGE_MAX_ADDED), and this cap is the same.
const shapedR2StageAppendCap = 100

// shapedR2StageMinted is the identity family the stage writes on purpose: each
// key AdminCreateAPIKey mints is three rows under it (the key, its hash index
// and its per-user index), and the stage adds exactly those.
const shapedR2StageMinted = shapedR2AuthKey

// shapedR2StageFindings compares the store as it was before the identity stage
// (before, a hard-linked copy) with the store after it (after), given the number
// of keys the stage minted, and reports every watched key removed, every value
// changed, and every key added outside shapedR2StageAppended and the minted keys.
func shapedR2StageFindings(t *testing.T, before, after string, minted int) []string {
	t.Helper()
	var fd shapedR2Findings
	d := shapedR2DiffStores(t, before, after)
	for p, tl := range d.removed {
		if may, ok := shapedR2StageWritten[p]; ok && int64(tl.n) <= may.Removed {
			t.Logf("identity stage removed %d keys of %s (%s)", tl.n, p, may.Why)
			continue
		}
		fd.add("the identity stage removed %d keys of family %s, e.g. %q", tl.n, p, tl.eg)
	}
	for p, tl := range d.changed {
		if may, ok := shapedR2StageWritten[p]; ok && int64(tl.n) <= may.Changed {
			t.Logf("identity stage rewrote %d values of %s (%s)", tl.n, p, may.Why)
			continue
		}
		fd.add("the identity stage changed %d values of family %s, e.g. %q", tl.n, p, tl.eg)
	}
	got := 0
	if tl := d.added[shapedR2StageMinted]; tl != nil {
		got = tl.n
	}
	if want := 3 * minted; got != want {
		fd.add("the identity stage added %d rows under %q for %d minted keys, want %d (key, hash index, per-user index)", got, shapedR2StageMinted, minted, want)
	}
	for p, tl := range d.added {
		switch _, ok := shapedR2StageAppended[p]; {
		case p == shapedR2StageMinted:
		case !ok:
			fd.add("the identity stage added %d keys to family %s, which is not a stage-appended family, e.g. %q", tl.n, p, tl.eg)
		case tl.n > shapedR2StageAppendCap:
			fd.add("the identity stage added %d keys to family %s, which held %d (cap %d), e.g. %q", tl.n, p, d.before[p], shapedR2StageAppendCap, tl.eg)
		default:
			t.Logf("identity stage appended %d keys to %s", tl.n, p)
		}
	}
	sort.Strings(fd.list)
	return fd.result()
}

// TestShapedR2StageFindings pins what the identity stage's self-check refuses,
// on two small stores: a stage that mints its keys and writes its own activity
// entry passes, and each way a stage can rewrite the generated store fails with
// the family named. Without it a check that never fires would look the same as a
// stage that never rewrites anything.
func TestShapedR2StageFindings(t *testing.T) {
	base := map[string]string{
		"act:change:01M8BATCAVE0000000000000001":                      `{"msg":"Gotham"}`,
		"act:debug:01M8BATCAVE0000000000000002":                       `{"msg":"Arkham"}`,
		"act:lvl:debug:01M8BATCAVE0000000000000002":                   "debug:01M8BATCAVE0000000000000002",
		"opv2:log:01M8BATCAVE0000000000000003:1":                      `{"line":"Wayne Manor"}`,
		"opv2:err:01M8BATCAVE0000000000000003":                        `{"err":"Joker"}`,
		"c/auth/user\x00\x01" + "01M8BATCAVE0000000000000004\x00\x01": `{"name":"bruce"}`,
	}
	// The stage's own writes: one minted key (three rows) and its activity entry.
	minted := map[string]string{
		shapedR2AuthKey + "01M8BATCAVE0000000000000005\x00\x01":                                                       `{"name":"batarang-0001"}`,
		shapedR2AuthKey + "h\x00\x01" + "f00d\x00\x01":                                                                "01M8BATCAVE0000000000000005",
		shapedR2AuthKey + "u\x00\x01" + "01M8BATCAVE0000000000000004\x00\x01" + "01M8BATCAVE0000000000000005\x00\x01": "",
		"act:debug:01M8BATCAVE0000000000000006":                                                                       `{"msg":"built"}`,
		"act:lvl:debug:01M8BATCAVE0000000000000006":                                                                   "debug:01M8BATCAVE0000000000000006",
	}
	write := func(t *testing.T, rows ...map[string]string) string {
		t.Helper()
		dir := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Dir(r2StoreDB(dir)), 0o755))
		db, err := pebble.Open(r2StoreDB(dir), &pebble.Options{FormatMajorVersion: database.PebbleFormatMajorVersion})
		require.NoError(t, err)
		for _, m := range rows {
			for k, v := range m {
				if v == "\x00delete" {
					require.NoError(t, db.Delete([]byte(k), pebble.Sync))
					continue
				}
				require.NoError(t, db.Set([]byte(k), []byte(v), pebble.Sync))
			}
		}
		require.NoError(t, db.Close())
		return dir
	}
	before := write(t, base)

	t.Run("the stage's own writes pass", func(t *testing.T) {
		assert.Empty(t, shapedR2StageFindings(t, before, write(t, base, minted), 1))
	})
	for _, c := range []struct {
		name   string
		edit   map[string]string
		minted int
		want   string
	}{
		{"a value rewritten in place", map[string]string{"opv2:log:01M8BATCAVE0000000000000003:1": `{"line":"Ace Chemicals"}`}, 1,
			"changed 1 values of family opv2:log:"},
		{"an identity record rewritten", map[string]string{"c/auth/user\x00\x01" + "01M8BATCAVE0000000000000004\x00\x01": `{"name":"selina"}`}, 1,
			"changed 1 values of family c/auth/user"},
		{"a key removed", map[string]string{"act:change:01M8BATCAVE0000000000000001": "\x00delete"}, 1,
			"removed 1 keys of family act:change:"},
		{"a key added to an unnamed family", map[string]string{"opv2:err:01M8BATCAVE0000000000000007": `{"err":"Riddler"}`}, 1,
			"added 1 keys to family opv2:err:, which is not a stage-appended family"},
		{"more key rows than keys minted", nil, 2,
			"added 3 rows under"},
		{"more than the cap added to an appended family", func() map[string]string {
			m := map[string]string{}
			for i := range shapedR2StageAppendCap {
				m[fmt.Sprintf("act:lvl:debug:01M8ARKHAM%016d", i)] = "debug:01M8BATCAVE0000000000000006"
			}
			return m
		}(), 1, fmt.Sprintf("added %d keys to family act:lvl:", shapedR2StageAppendCap+1)},
	} {
		t.Run(c.name, func(t *testing.T) {
			found := shapedR2StageFindings(t, before, write(t, base, minted, c.edit), c.minted)
			require.NotEmpty(t, found, "the stage check accepted %s", c.name)
			assert.Contains(t, strings.Join(found, "\n"), c.want)
		})
	}
}

// shapedR2Invariants is every invariant over the store at dir, generated at
// scale (the job's full run is 1, the cell passes its own).
func shapedR2Invariants(t *testing.T, dir, report string, scale float64) []string {
	t.Helper()
	exp := shapedR2LoadExpect(t, report, scale)
	found := shapedR2StaticFindings(t, dir, exp)
	if len(found) > 0 {
		return found // a boot of a store already broken proves nothing more
	}
	return shapedR2BootFindings(t, dir)
}

// TestShapedR2Store_ScaleInvariants holds the store at R2STORE_SHAPED_STORE to the
// invariants above, against $R2STORE_SHAPED_OUT/generator_report.json, which must
// describe a store generated at scale 1 (the job's full run). It runs on a copy,
// so the store the boot-time test measured is left as it was.
func TestShapedR2Store_ScaleInvariants(t *testing.T) {
	src := os.Getenv(shapedR2StoreEnv)
	if src == "" {
		t.Skipf("%s is not set: no R2-shaped store to check", shapedR2StoreEnv)
	}
	out := os.Getenv(shapedR2OutEnv)
	require.NotEmpty(t, out, "%s: where generator_report.json is", shapedR2OutEnv)
	for _, f := range shapedR2Invariants(t, src, filepath.Join(out, shapedR2ReportFile), 1) {
		t.Error(f)
	}
}

// shapedR2CellGenerate generates the store at the cell's scale into dir with the
// job's own driver, and returns the store and its report.
func shapedR2CellGenerate(t *testing.T, dir string) (store, report string) {
	t.Helper()
	root := r2RepoRoot(t)
	store, report = filepath.Join(dir, "store"), filepath.Join(dir, shapedR2ReportFile)
	cmd := exec.Command("python3", filepath.Join(root, "scripts", "r2corpus", "gen_r2_shaped_store.py"),
		"--out", store, "--report", report, "--scale", fmt.Sprint(shapedR2CellScale))
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	require.NoErrorf(t, err, "the generator at scale %v:\n%s", shapedR2CellScale, out)
	return store, report
}

// TestShapedR2Generator_Cell is the fast cell of the job: the generator at a
// tenth of the P1 counts through the scale invariants, and the invariants through
// the mutants that must break them. The mutants break one thing in a copy of the
// generated store each, and the invariants must report it; the last refuses an
// input the generator has no template for. It builds on a throwaway directory.
func TestShapedR2Generator_Cell(t *testing.T) {
	if os.Getenv(shapedR2CellEnv) == "" {
		t.Skipf("%s is not set: the cell is for CI and local checks of the generator", shapedR2CellEnv)
	}
	root := r2RepoRoot(t)
	var store, report string
	// The generated store outlives the subtest that makes it: the mutants copy it.
	genDir := t.TempDir()

	t.Run("fixture holds the invariants", func(t *testing.T) {
		// The committed fixture itself: the invariants must not reject the store
		// the generator starts from, or they would reject every grown one.
		fixture := copyR2Store(t)
		exp := shapedR2FixtureExpect(t, fixture)
		assert.Empty(t, shapedR2StaticFindings(t, fixture, exp))
		assert.Empty(t, shapedR2BootFindings(t, fixture))
	})

	t.Run("generated store holds the invariants", func(t *testing.T) {
		store, report = shapedR2CellGenerate(t, genDir)
		assert.Empty(t, shapedR2Invariants(t, store, report, shapedR2CellScale))
	})
	require.NotEmpty(t, store, "no generated store to mutate")

	mutant := func(t *testing.T, name string, edit func(db *pebble.DB), want string) {
		t.Helper()
		work := t.TempDir()
		shapedR2CopyStoreWritable(t, store, work)
		shapedR2EditRows(t, work, edit)
		found := shapedR2StaticFindings(t, work, shapedR2LoadExpect(t, report, shapedR2CellScale))
		require.NotEmptyf(t, found, "mutant %q: the invariants accepted a broken store", name)
		assert.Contains(t, strings.Join(found, "\n"), want, name)
	}
	firstKey := func(db *pebble.DB, prefix string) []byte {
		it, err := db.NewIter(&pebble.IterOptions{LowerBound: []byte(prefix), UpperBound: []byte(prefix + "\xff")})
		require.NoError(t, err)
		defer it.Close()
		require.True(t, it.First(), "no row under %q to break", prefix)
		return append([]byte(nil), it.Key()...)
	}

	t.Run("mutant corrupt reference is caught", func(t *testing.T) {
		// One activity entry deleted: its index rows now point at nothing.
		mutant(t, "entry deleted", func(db *pebble.DB) {
			require.NoError(t, db.Delete(firstKey(db, "act:change:"), pebble.Sync))
		}, "which does not exist")
	})

	t.Run("mutant drop family is caught", func(t *testing.T) {
		// A whole family gone: the counts no longer match the generator's report.
		mutant(t, "family dropped", func(db *pebble.DB) {
			p := append([]byte(shapedR2TasksPrefix), keys.Prefix(keys.Str("row"))...)
			require.NoError(t, db.DeleteRange(p, keys.PrefixEnd(p), pebble.Sync))
		}, "family c/tasks/row holds 0 keys")
	})

	t.Run("mutant orphan run rows are caught", func(t *testing.T) {
		// One run record deleted: its pages, checkpoints and indexes now belong
		// to no run.
		mutant(t, "run deleted", func(db *pebble.DB) {
			require.NoError(t, db.Delete(firstKey(db, shapedR2TasksPrefix+"run\x00\x01"), pebble.Sync))
		}, "which has no run record")
	})

	t.Run("mutant drop api key index is caught", func(t *testing.T) {
		// One key's hash index row gone: the key can no longer be found by its token.
		mutant(t, "index dropped", func(db *pebble.DB) {
			require.NoError(t, db.Delete(firstKey(db, shapedR2AuthKey+"h\x00\x01"), pebble.Sync))
		}, "has no hash index row")
	})

	t.Run("unpinned family without template is refused", func(t *testing.T) {
		// A copy of the fixture with every row of a family the generator grows
		// deleted: it has nothing to clone and is in no pinned-absent set, so the
		// row writer must exit non-zero and name the family.
		work := copyR2Store(t)
		shapedR2EditRows(t, work, func(db *pebble.DB) {
			require.NoError(t, db.DeleteRange([]byte("act:debug:"), []byte("act:debug:\xff"), pebble.Sync))
		})
		exe := filepath.Join(t.TempDir(), "shapedr2")
		build := exec.Command("go", "build", "-tags", "r2corpus_shaped_r2", "-o", exe, "./scripts/r2corpus/shapedr2")
		build.Dir = root
		out, err := build.CombinedOutput()
		require.NoErrorf(t, err, "building the row writer:\n%s", out)
		run := exec.Command(exe, "-mode", "generate", "-store", r2StoreDB(work),
			"-counts", filepath.Join(root, "internal", "books", shapedR2P1Counts),
			"-scale", "0.1", "-report", filepath.Join(t.TempDir(), "r.json"))
		run.Dir = root
		out, err = run.CombinedOutput()
		var ee *exec.ExitError
		require.ErrorAs(t, err, &ee, "the row writer accepted a family with no template:\n%s", out)
		assert.NotZero(t, ee.ExitCode())
		assert.Contains(t, string(out), "act:debug:")
		assert.Contains(t, string(out), "not in the pinned absent set")
	})
}

// shapedR2FixtureExpect is the expectation of the committed fixture itself: the
// key count of every P1 family as it stands, and the API keys core holds.
func shapedR2FixtureExpect(t *testing.T, dir string) shapedR2Expect {
	t.Helper()
	prefixes := shapedR2P1Prefixes(t)
	e := shapedR2Expect{Families: map[string]int64{}}
	shapedR2Walk(t, dir, func(k, v []byte) {
		if p := shapedR2FamilyOf(prefixes, k); p != "" {
			e.Families[p]++
		}
		if f := shapedR2TaskFamily(k); f != "" {
			e.Families[f]++
		}
		if bytes.HasPrefix(k, []byte(shapedR2AuthKey)) {
			rest := string(k[len(shapedR2AuthKey):])
			if !strings.HasPrefix(rest, "h\x00\x01") && !strings.HasPrefix(rest, "u\x00\x01") {
				e.APIKeys++
			}
		}
	})
	return e
}

// shapedR2CopyStoreWritable is shapedR2CopyStore with every file a real copy, for
// a mutant that opens the store for writing (hard-linked tables are never written
// by Pebble, but a mutant must not share a byte with the store it is compared to).
func shapedR2CopyStoreWritable(t *testing.T, src, dst string) {
	t.Helper()
	require.NoError(t, copyR2StoreTree(src, dst))
}
