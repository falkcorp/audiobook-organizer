// file: scripts/r2corpus/shapedr2/generate_test.go
// version: 0.1.0
// guid: c8f31a56-0e92-4d7b-a4c3-6b15e9d02f78
// last-edited: 2026-11-28

//go:build r2corpus_shaped_r2

package main

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
	s := &seedUnits{ops: []*unit{{id: gen, slots: []slot{{lit: gen, kind: kRole, role: rOp}}}}}
	err := s.checkNamespace()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already holds")
	assert.Contains(t, err.Error(), gen)

	clean := &seedUnits{ops: []*unit{{id: "x", slots: []slot{{lit: "01M72KQH0F5807X9C134F6NXN8", kind: kRole, role: rOp}}}}}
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

// runHashMismatches returns the ids of operations whose opv3:prog record names a
// v2_row_hash other than the hash of the stored opv2:op row, and the number of
// operations checked.
func runHashMismatches(t *testing.T, path string) (bad []string, checked int) {
	t.Helper()
	db, err := pebble.Open(path, &pebble.Options{ReadOnly: true})
	require.NoError(t, err)
	defer db.Close()
	it, err := db.NewIter(&pebble.IterOptions{LowerBound: []byte("opv2:op:"), UpperBound: []byte("opv2:op:\xff")})
	require.NoError(t, err)
	defer it.Close()
	for ok := it.First(); ok; ok = it.Next() {
		id := strings.TrimPrefix(string(it.Key()), "opv2:op:")
		raw, closer, err := db.Get([]byte("opv3:prog:" + id))
		require.NoError(t, err, id)
		var run struct {
			Hash string `json:"v2_row_hash"`
		}
		require.NoError(t, json.Unmarshal(raw, &run))
		_ = closer.Close()
		checked++
		if run.Hash != opsV3RowHash(it.Value()) {
			bad = append(bad, id)
		}
	}
	require.NoError(t, it.Error())
	return bad, checked
}

func TestRunHash_FixtureRunsNameTheirRows(t *testing.T) {
	bad, checked := runHashMismatches(t, copyFixture(t))
	require.Equal(t, 57, checked, "the fixture's operations")
	assert.Empty(t, bad, "the fixture's own runs disagree with opsV3RowHash, so the derivation here is wrong")
}

func TestRunHash_EveryCloneNamesItsOwnRow(t *testing.T) {
	path := copyFixture(t)
	_, err := generate(path, p1CountsPath, 0.01, 2, true)
	require.NoError(t, err)
	bad, checked := runHashMismatches(t, path)
	assert.Greater(t, checked, 200, "the clones were generated")
	assert.Empty(t, bad, "a clone whose prog record names another row is rewritten by every boot")
}

// planInputs is the committed fixture's seed and the P1 counts, for newGen.
func planInputs(t *testing.T) (*fixture, *seedUnits, []p1Family) {
	t.Helper()
	fx, err := loadFixture(copyFixture(t), newClassifier())
	require.NoError(t, err)
	seed, err := buildSeed(fx)
	require.NoError(t, err)
	p1, err := loadCounts(p1CountsPath)
	require.NoError(t, err)
	return fx, seed, p1
}

func TestPlan_AChildFamilyBeyondItsParentIsRefused(t *testing.T) {
	fx, seed, p1 := planInputs(t)
	_, err := newGen(fx, seed, p1, 1)
	require.NoError(t, err, "the P1 counts themselves")

	// Each of these takes at most one row per parent clone (quota(...) == 1): a
	// count above the parent's would be dropped silently, so the plan is refused.
	// (act:debug: is one of its own parents, the m entries, so it cannot exceed
	// them.)
	for child, parents := range map[string][]string{
		"opv2:state:": {"opv2:op:"},
		"opv3:ckpt:":  {"opv2:op:"},
		"act:op:":     {"act:change:", "act:debug:"},
	} {
		counts := append([]p1Family(nil), p1...)
		var parent int64
		for _, p := range parents {
			parent += counts[famOf(p)].Keys
		}
		counts[famOf(child)].Keys = parent + 100
		_, err := newGen(fx, seed, counts, 1)
		if assert.Errorf(t, err, "%s above its parent was accepted", child) {
			assert.Contains(t, err.Error(), child)
			assert.Contains(t, err.Error(), "dropped")
		}
	}
}

func TestPlan_AShortfallIsAnError(t *testing.T) {
	fx, seed, p1 := planInputs(t)
	g, err := newGen(fx, seed, p1, 0.01)
	require.NoError(t, err)
	// Nothing written: every grown family with no reason is short of its plan.
	err = g.shortfall(g.report())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "opv2:log:")
	assert.Contains(t, err.Error(), "gives no reason")

	// Every family on its plan, but events asked of templates with fewer.
	for i := range g.plans {
		g.keys[i].Store(g.plans[i].clones)
	}
	require.NoError(t, g.shortfall(g.report()), "a run on its plan")
	g.evtShort.Store(4)
	err = g.shortfall(g.report())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "event_shortfall")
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
	// The committed fixture plants one torn opv3:run: value (the overlay's corrupt
	// case) on an operation that is otherwise a template. Tear one row more in
	// every other pool (an operation row and an event of two other template
	// operations, an activity entry, a log, an error, a plan row), so the test
	// does not rest on the plant.
	pristine, err := loadFixture(copyFixture(t), newClassifier())
	require.NoError(t, err)
	seed, err := buildSeed(pristine)
	require.NoError(t, err)
	require.Len(t, seed.skipped, 1, "the fixture's planted torn row")
	assert.True(t, strings.HasPrefix(seed.skipped[0], "opv3:run:"), seed.skipped[0])
	cloneable := map[string]bool{}
	for _, u := range seed.ops {
		cloneable[u.id] = true
		assert.NotContains(t, seed.skipped[0], u.id, "the planted torn operation is a template")
	}

	path := copyFixture(t)
	db, err := pebble.Open(path, &pebble.Options{})
	require.NoError(t, err)
	// pick is the first row under prefix whose value parses and that ok accepts.
	pick := func(prefix string, ok func(parts []string) bool) (string, []byte) {
		it, err := db.NewIter(&pebble.IterOptions{LowerBound: []byte(prefix), UpperBound: []byte(prefix + "\xff")})
		require.NoError(t, err)
		defer func() { require.NoError(t, it.Close()) }()
		for more := it.First(); more; more = it.Next() {
			if json.Valid(it.Value()) && ok(strings.Split(string(it.Key()), ":")) {
				return string(it.Key()), append([]byte(nil), it.Value()...)
			}
		}
		t.Fatalf("no row under %s to tear", prefix)
		return "", nil
	}
	any := func([]string) bool { return true }
	opKey, _ := pick("opv2:op:", func(p []string) bool { return cloneable[p[2]] })
	tornOps := map[string]bool{strings.Split(opKey, ":")[2]: true}
	evtKey, _ := pick("opv3:evt:", func(p []string) bool { return cloneable[p[2]] && !tornOps[p[2]] })
	tornOps[strings.Split(evtKey, ":")[2]] = true
	torn := []string{opKey, evtKey}
	for _, prefix := range []string{"act:change:", "opv2:log:", "opv2:err:", "opv2:row:"} {
		k, _ := pick(prefix, any)
		torn = append(torn, k)
	}
	for _, k := range torn {
		v, closer, err := db.Get([]byte(k))
		require.NoError(t, err)
		half := append([]byte(nil), v[:len(v)/2]...)
		require.NoError(t, closer.Close())
		require.NoError(t, db.Set([]byte(k), half, pebble.Sync))
	}
	require.NoError(t, db.Close())

	fx, err := loadFixture(path, newClassifier())
	require.NoError(t, err)
	seed, err = buildSeed(fx)
	require.NoError(t, err)
	for _, k := range torn {
		assert.Contains(t, seed.skipped, k)
	}
	assert.Len(t, seed.skipped, len(torn)+1, "the torn rows and the plant")
	for _, u := range seed.ops {
		assert.Falsef(t, tornOps[u.id], "operation %s with a torn row is still a template", u.id)
	}

	before := invalidByFamily(t, path)
	want := map[string]int64{"opv3:run:": 1}
	cl := newClassifier()
	for _, k := range torn {
		want[famTable[cl.of([]byte(k))].prefix]++
	}
	require.Equal(t, want, before)
	rep, err := generate(path, p1CountsPath, 0.01, 2, true)
	require.NoError(t, err)
	assert.EqualValues(t, len(torn)+1, rep.SkippedTemplates)
	assert.Equal(t, before, invalidByFamily(t, path), "a torn row was cloned")
}

func TestReport_MetaValueBytesAreTheRewrittenValue(t *testing.T) {
	path := copyFixture(t)
	rep, err := generate(path, p1CountsPath, 0.01, 2, true)
	require.NoError(t, err)
	db, err := pebble.Open(path, &pebble.Options{ReadOnly: true})
	require.NoError(t, err)
	defer db.Close()
	it, err := db.NewIter(&pebble.IterOptions{LowerBound: []byte("opv3:meta:"), UpperBound: []byte("opv3:meta:\xff")})
	require.NoError(t, err)
	var stored int64
	for ok := it.First(); ok; ok = it.Next() {
		stored += int64(len(it.Value()))
	}
	require.NoError(t, it.Close())
	require.Positive(t, stored)
	for _, f := range rep.Families {
		if f.Prefix == "opv3:meta:" {
			assert.Equal(t, stored, f.RawValBytes, "the report's opv3:meta: value bytes")
			return
		}
	}
	t.Fatal("the report has no opv3:meta: family")
}
