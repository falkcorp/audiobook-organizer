// file: scripts/r2corpus/shapedr2/generate_test.go
// version: 0.2.0
// guid: c8f31a56-0e92-4d7b-a4c3-6b15e9d02f78
// last-edited: 2026-12-07

//go:build r2corpus_shaped_r2

package main

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/mediacore/tasks"
)

// The row writer's own rules, which the job's cell cannot reach from internal/books
// (this is a main package): only the one named free-text field of a family grows,
// a store that holds the generator's own output is refused, and the generated IDs
// never collide with a fixture ID's shape.

func TestPad_OnlyTheNamedFieldGrows(t *testing.T) {
	raw := []byte(`{"id":1794310390546953248,"token_hash":"` + strings.Repeat("a", 64) + `","timestamp":"2026-11-10T11:33:10.752477143Z","summary":"started","tags":["x"],"level":"info"}`)
	tpl := compile(raw, nil, "summary")
	require.True(t, tpl.sized, "the named string field is the pad point")

	for _, want := range []int{len(raw) + 500, len(raw) - 3, len(raw)} {
		got := tpl.build(nil, nil, want)
		require.True(t, json.Valid(got), "%d: %s", want, got)
		var before, after map[string]any
		require.NoError(t, json.Unmarshal(raw, &before))
		require.NoError(t, json.Unmarshal(got, &after))
		for k, v := range before {
			if k == "summary" {
				continue
			}
			assert.Equal(t, v, after[k], "field %q changed when the value was resized to %d", k, want)
		}
		assert.Len(t, after["token_hash"], 64, "a hash must stay a 64-character SHA-256")
	}
	assert.Equal(t, len(raw)+500, len(tpl.build(nil, nil, len(raw)+500)))
}

func TestPad_TypedFieldsAreNeverPadPoints(t *testing.T) {
	raw := []byte(`{"id":7,"token_hash":"` + strings.Repeat("b", 64) + `","summary":"s","nested":{"summary":"inner"},"n":null}`)
	for _, name := range []string{"id", "n", "missing", "nested.summary"} {
		tpl := compile(raw, nil, name)
		assert.Falsef(t, tpl.sized, "%q has no top-level string value and must not pad", name)
		assert.Equal(t, string(raw), string(tpl.build(nil, nil, len(raw)+100)), "%q: an unpadded template builds the row as it was", name)
	}
	// The named field of a NESTED object is not the top-level one.
	tpl := compile(raw, nil, "summary")
	got := tpl.build(nil, nil, len(raw)+40)
	var doc struct {
		Summary string `json:"summary"`
		Nested  struct {
			Summary string `json:"summary"`
		} `json:"nested"`
	}
	require.NoError(t, json.Unmarshal(got, &doc))
	assert.Equal(t, "inner", doc.Nested.Summary)
	assert.Greater(t, len(doc.Summary), 1)
}

func TestNamespace_GeneratedIDsAreRecognisedAndFixtureIDsAreNot(t *testing.T) {
	for role := 0; role < nRoles; role++ {
		for _, n := range []int64{0, 1, 584, 43_745_789, 1<<40 - 1} {
			id := ulid(1794310390546, role, n)
			assert.Truef(t, isGeneratedID(id), "ulid(role %d, n %d) = %s is not recognised", role, n, id)
		}
	}
	// A fixture ID: random bits in the tail.
	for _, id := range []string{"01M72KQH0F5807X9C134F6NXN8", "01M731PC0SK43T7036V3AHDJB4", "01M72KQHXM3TJDMDBTC8G90416"} {
		assert.Falsef(t, isGeneratedID(id), "%s looks generated", id)
	}
	assert.False(t, isGeneratedID("short"))
	assert.False(t, isGeneratedID(strings.Repeat("U", 26)), "U is not a Crockford digit")
}

func TestNamespace_ASourceHoldingGeneratedIDsIsRefused(t *testing.T) {
	gen := ulid(1794310390546, rOp, 3)
	s := &seedUnits{entries: []*unit{{slots: []slot{{lit: gen, kind: kRole, role: rOp}}}}}
	err := s.checkNamespace()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already holds")
	assert.Contains(t, err.Error(), gen)

	clean := &seedUnits{entries: []*unit{{slots: []slot{{lit: "01M72KQH0F5807X9C134F6NXN8", kind: kRole, role: rOp}}}}}
	assert.NoError(t, clean.checkNamespace())
}

func TestPad_NeverCutsIntoASlotValue(t *testing.T) {
	// The named field's content starts with a slot: shrinking the value must stop
	// at the segment boundary and leave the clone's own ID whole.
	id := "01M72KQH0F5807X9C134F6NXN8"
	raw := []byte(`{"id":"x","summary":"` + id + ` tail"}`)
	tpl := compile(raw, []slot{{lit: id, kind: kRole, role: rOp}}, "summary")
	require.True(t, tpl.sized)
	vals := []string{ulid(1794310390546, rOp, 7)} // indexed by slot
	got := tpl.build(nil, vals, 10)               // far below the template's own size
	require.True(t, json.Valid(got), "%s", got)
	assert.Contains(t, string(got), vals[0])
}

// fixtureDir and p1CountsPath are the committed inputs, from this package's directory.
const (
	fixtureDir   = "../../../internal/books/testdata/r2store"
	p1CountsPath = "../../../internal/books/testdata/r2corpus/p1_counts.json"
)

// copyFixture copies the committed R2 store into a temporary directory and returns
// the Pebble directory inside it.
func copyFixture(t *testing.T) string {
	t.Helper()
	dst := t.TempDir()
	require.NoError(t, filepath.WalkDir(fixtureDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(fixtureDir, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, raw, 0o644)
	}))
	return filepath.Join(dst, "db", "audiobooks.pebble")
}

// taskCensus is a raw scan of the store's c/tasks/ keyspace: keys per family,
// the run IDs, the per-run keys whose run does not exist, and the torn values.
type taskCensus struct {
	families map[string]int64
	runs     map[string]bool
	orphans  []string
	torn     int64
}

func censusTasks(t *testing.T, path string) taskCensus {
	t.Helper()
	db, err := pebble.Open(path, &pebble.Options{ReadOnly: true})
	require.NoError(t, err)
	defer db.Close()
	c := taskCensus{families: map[string]int64{}, runs: map[string]bool{}}
	var owned [][2]string
	it, err := db.NewIter(&pebble.IterOptions{LowerBound: []byte(tasksPrefix), UpperBound: []byte("c/tasks0")})
	require.NoError(t, err)
	for ok := it.First(); ok; ok = it.Next() {
		f := taskFamily(it.Key())
		require.NotEmpty(t, f, "%q", it.Key())
		c.families[f]++
		if tornCore(it.Value()) {
			c.torn++
		}
		if id := taskRunOf(it.Key()); id != "" {
			if f == tasksPrefix+"run" {
				c.runs[id] = true
			}
			owned = append(owned, [2]string{string(it.Key()), id})
		}
	}
	require.NoError(t, it.Error())
	require.NoError(t, it.Close())
	for _, o := range owned {
		if !c.runs[o[1]] {
			c.orphans = append(c.orphans, o[0])
		}
	}
	return c
}

func TestTasks_FixtureRunsAreTemplates(t *testing.T) {
	path := copyFixture(t)
	seed, err := loadTasksSeed(context.Background(), path)
	require.NoError(t, err)
	c := censusTasks(t, path)
	require.Len(t, seed.kindOf, len(c.runs), "every fixture run is read through core")
	assert.NotEmpty(t, seed.runs)
	assert.Less(t, len(seed.runs), len(c.runs), "the fixture's in-flight runs are no templates")
	for _, r := range seed.runs {
		assert.Truef(t, r.rec.State.Terminal(), "run %s (%s) is a template", r.rec.ID, r.rec.State)
	}
	assert.Empty(t, seed.skipped, "the fixture's runs hold no torn row (M4 quarantined the planted one)")
	assert.Empty(t, c.orphans, "the fixture holds per-run rows of no run")
	assert.NotEmpty(t, seed.logPool)
	assert.NotEmpty(t, seed.rowPool)
}

func TestTasks_EveryCloneIsACoreRun(t *testing.T) {
	path := copyFixture(t)
	before := censusTasks(t, path)
	rep, err := generate(path, p1CountsPath, 0.01, 2, true)
	require.NoError(t, err)
	after := censusTasks(t, path)
	assert.Empty(t, after.orphans, "a clone's row names a run that does not exist")
	assert.Zero(t, after.torn)
	assert.Greater(t, len(after.runs), len(before.runs)+100, "the clones were generated")

	// Every run reads back through core, a clone with the log lines and plan
	// rows its plan gave it.
	ctx := context.Background()
	sc, err := openScratch(ctx, false)
	require.NoError(t, err)
	defer func() { require.NoError(t, sc.close()) }()
	ro, err := sc.db.Admin().OpenReadOnly(ctx, path)
	require.NoError(t, err)
	defer func() { require.NoError(t, ro.Close()) }()
	ks, err := ro.Keyspace(tasksOwner)
	require.NoError(t, err)
	runs := tasks.NativeStores(ks).Runs
	var logs, rows int64
	for id := range after.runs {
		rec, err := runs.Get(ctx, tasks.RunID(id))
		require.NoError(t, err, id)
		if before.runs[id] {
			continue
		}
		require.True(t, isGeneratedID(id), "%s is no generated ID", id)
		require.True(t, rec.State.Terminal(), "clone %s is %s", id, rec.State)
		var n uint64
		for cur, more := "", true; more; {
			more = false
			for e, err := range runs.Pages(ctx, rec.ID, tasks.PageQuery{Page: tasks.PageLog, After: cur, Limit: 1000}) {
				require.NoError(t, err)
				n++
				require.Equal(t, n, e.Seq, "clone %s log numbering", id)
				cur, more = e.Key, true
			}
		}
		require.Equal(t, rec.Seq.Log, n, "clone %s: Seq.Log names the lines it holds", id)
		logs += int64(n)
		for _, err := range runs.Rows(ctx, rec.ID) {
			require.NoError(t, err)
			rows++
		}
	}
	got := map[string]taskFamilyReport{}
	for _, f := range rep.Tasks.Families {
		got[f.Family] = f
	}
	assert.Equal(t, logs, got[tasksPrefix+"page/log"].Generated)
	assert.Equal(t, rows, got[tasksPrefix+"row"].Generated)
	for _, f := range []string{tasksPrefix + "run", tasksPrefix + "page/log", tasksPrefix + "row"} {
		assert.Zero(t, got[f].Deviation, "%s lands on its target", f)
	}
}

// planInputs is the committed fixture's seed and the P1 counts, for newGen.
func planInputs(t *testing.T) (*fixture, *seedUnits, *tasksSeed, []p1Family) {
	t.Helper()
	path := copyFixture(t)
	fx, err := loadFixture(path, newClassifier())
	require.NoError(t, err)
	ts, err := loadTasksSeed(context.Background(), path)
	require.NoError(t, err)
	seed, err := buildSeed(fx, ts.kindOf)
	require.NoError(t, err)
	p1, err := loadCounts(p1CountsPath)
	require.NoError(t, err)
	return fx, seed, ts, p1
}

func TestPlan_AChildFamilyBeyondItsParentIsRefused(t *testing.T) {
	fx, seed, ts, p1 := planInputs(t)
	_, err := newGen(fx, seed, ts, p1, 1)
	require.NoError(t, err, "the P1 counts themselves")

	// act:op: takes at most one row per entry clone (quota(...) == 1): a count
	// above the entries' would be dropped silently, so the plan is refused.
	// (act:debug: is one of its own parents, the m entries, so it cannot exceed
	// them.)
	counts := append([]p1Family(nil), p1...)
	parent := counts[famOf("act:change:")].Keys + counts[famOf("act:debug:")].Keys
	counts[famOf("act:op:")].Keys = parent + 100
	_, err = newGen(fx, seed, ts, counts, 1)
	if assert.Error(t, err, "act:op: above its parent was accepted") {
		assert.Contains(t, err.Error(), "act:op:")
		assert.Contains(t, err.Error(), "dropped")
	}
}

func TestPlan_AShortfallIsAnError(t *testing.T) {
	fx, seed, ts, p1 := planInputs(t)
	g, err := newGen(fx, seed, ts, p1, 0.01)
	require.NoError(t, err)
	// Nothing written: every grown family with no reason, and every planned
	// c/tasks/ family, is short of its plan.
	err = g.shortfall(g.report())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "act:change:")
	assert.Contains(t, err.Error(), "gives no reason")
	assert.Contains(t, err.Error(), tasksPrefix+"page/log")

	// Every family on its plan.
	for i := range g.plans {
		g.keys[i].Store(g.plans[i].clones)
	}
	g.tcount[tasksPrefix+"run"] = &[3]int64{g.tp.nRuns}
	g.tcount[tasksPrefix+"page/log"] = &[3]int64{g.tp.nLogs}
	g.tcount[tasksPrefix+"row"] = &[3]int64{g.tp.nRows}
	require.NoError(t, g.shortfall(g.report()), "a run on its plan")

	// One run short.
	g.tcount[tasksPrefix+"run"] = &[3]int64{g.tp.nRuns - 1}
	err = g.shortfall(g.report())
	require.Error(t, err)
	assert.Contains(t, err.Error(), tasksPrefix+"run")
}

// invalidByFamily is a scan's torn-value count per family prefix.
func invalidByFamily(t *testing.T, path string) map[string]int64 {
	t.Helper()
	rep, err := scanStore(path)
	require.NoError(t, err)
	out := map[string]int64{}
	for _, f := range rep.Families {
		if f.InvalidJSON > 0 {
			out[f.Prefix] = f.InvalidJSON
		}
	}
	return out
}

func TestTorn_ATornTemplateIsNeverCloned(t *testing.T) {
	// Tear one row in each pool: an activity entry, and a run's record and
	// another run's page (log or event) and checkpoint, so neither run is a
	// template and no clone copies the corruption.
	pristine := copyFixture(t)
	ts, err := loadTasksSeed(context.Background(), pristine)
	require.NoError(t, err)
	require.Empty(t, ts.skipped)
	cloneable := map[string]bool{}
	for _, r := range ts.runs {
		cloneable[string(r.rec.ID)] = true
	}

	path := copyFixture(t)
	db, err := pebble.Open(path, &pebble.Options{})
	require.NoError(t, err)
	// pick is the first row under prefix whose value parses and that ok accepts.
	pick := func(prefix string, ok func(k []byte) bool) string {
		it, err := db.NewIter(&pebble.IterOptions{LowerBound: []byte(prefix), UpperBound: []byte(prefix + "\xff")})
		require.NoError(t, err)
		defer func() { require.NoError(t, it.Close()) }()
		for more := it.First(); more; more = it.Next() {
			if !tornCore(it.Value()) && ok(it.Key()) {
				return string(it.Key())
			}
		}
		t.Fatalf("no row under %s to tear", prefix)
		return ""
	}
	tornRuns := map[string]bool{}
	ofCloneable := func(k []byte) bool { id := taskRunOf(k); return cloneable[id] && !tornRuns[id] }
	var torn []string
	for _, prefix := range []string{tasksPrefix + "run", tasksPrefix + "page", tasksPrefix + "ckpt"} {
		k := pick(prefix, ofCloneable)
		tornRuns[taskRunOf([]byte(k))] = true
		torn = append(torn, k)
	}
	entry := pick("act:change:", func([]byte) bool { return true })
	for _, k := range append(append([]string(nil), torn...), entry) {
		v, closer, err := db.Get([]byte(k))
		require.NoError(t, err)
		half := append([]byte(nil), v[:len(v)/2]...)
		require.NoError(t, closer.Close())
		require.NoError(t, db.Set([]byte(k), half, pebble.Sync))
	}
	require.NoError(t, db.Close())

	ts, err = loadTasksSeed(context.Background(), path)
	require.NoError(t, err)
	assert.ElementsMatch(t, torn, ts.skipped)
	for _, r := range ts.runs {
		assert.Falsef(t, tornRuns[string(r.rec.ID)], "run %s with a torn row is still a template", r.rec.ID)
	}
	fx, err := loadFixture(path, newClassifier())
	require.NoError(t, err)
	seed, err := buildSeed(fx, ts.kindOf)
	require.NoError(t, err)
	assert.Equal(t, []string{entry}, seed.skipped)

	beforeRows := invalidByFamily(t, path)
	require.Equal(t, map[string]int64{"act:change:": 1}, beforeRows)
	beforeTasks := censusTasks(t, path).torn
	require.EqualValues(t, len(torn), beforeTasks)
	rep, err := generate(path, p1CountsPath, 0.01, 2, true)
	require.NoError(t, err)
	assert.EqualValues(t, 1, rep.SkippedTemplates)
	assert.EqualValues(t, len(torn), rep.Tasks.SkippedTemplates)
	assert.Equal(t, beforeRows, invalidByFamily(t, path), "a torn entry was cloned")
	assert.Equal(t, beforeTasks, censusTasks(t, path).torn, "a torn run row was cloned")
}

func TestReport_TasksCountsAreTheStore(t *testing.T) {
	path := copyFixture(t)
	rep, err := generate(path, p1CountsPath, 0.01, 2, true)
	require.NoError(t, err)
	c := censusTasks(t, path)
	got := map[string]int64{}
	for _, f := range rep.Tasks.Families {
		got[f.Family] = f.Keys
		assert.Equal(t, f.FixtureKeys+f.Generated, f.Keys, f.Family)
	}
	assert.Equal(t, c.families, got, "the report's c/tasks/ counts are not the store's")
	for _, f := range rep.Families {
		if f.Disposition == dispCore {
			assert.Zero(t, f.Keys, "%s: the row writer wrote a raw row of a family core holds", f.Prefix)
		}
	}
}
