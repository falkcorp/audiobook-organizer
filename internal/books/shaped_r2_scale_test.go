// file: internal/books/shaped_r2_scale_test.go
// version: 0.1.0
// guid: 2e6a40b9-7d13-4c85-b9f0-d58c14a7e362
// last-edited: 2026-11-28

package books

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/mediacore/app"
)

// The scale invariants of the R2-shaped store, and the cell that proves they can
// fail. They are what makes the boot-time number of TestProductionShapedStoreR2_BootTime
// mean something: a generator that dropped a family, left an index pointing at
// nothing, or a boot that pruned rows would shorten the boot and pass the time
// budget with it.
//
//   - counts: every P1 family holds the key count generator_report.json says the
//     generator wrote, and core holds the API keys the identity stage reports;
//   - references: every activity index row names an entry that exists, every
//     operation row names an operation that exists, every API key has its hash
//     and per-user index rows and every index row has its key;
//   - boot: a boot of a copy of the store (app.New, then a clean Close) removes
//     no key, changes no value and adds no key, except the rows core itself
//     rewrites at boot (shapedR2BootRewrites), so every family's key count and
//     every ID, the API keys' among them, is the same after the boot as before;
//     the families no boot writes stay byte-identical, read as a stream.
//
// The cell (TestShapedR2Generator_Cell, gated on R2STORE_SHAPED_GENERATOR_CELL
// as the R0 job's cell is) runs the generator at a tenth of the P1 counts through
// all of that, then breaks one thing at a time in a copy and requires the
// invariants to report it.

const (
	shapedR2ReportFile = "generator_report.json"
	shapedR2CellEnv    = "R2STORE_SHAPED_GENERATOR_CELL"
	shapedR2CellScale  = 0.1
)

// shapedR2BootRewrites are the keys a boot of the fixture rewrites on its own: the
// storage epoch core stamps at open. A key outside this set that changes, appears
// or disappears across a boot is a finding.
var shapedR2BootRewrites = []string{
	"c/storage/epoch",
}

func shapedR2IsBootRewrite(k []byte) bool {
	for _, p := range shapedR2BootRewrites {
		if bytes.HasPrefix(k, []byte(p)) {
			return true
		}
	}
	return false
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

var shapedR2ULID = regexp.MustCompile(`[0-9A-Z]{26}`)

// shapedR2Expect is what the generator says it wrote (counts only).
type shapedR2Expect struct {
	// Families is the key count per P1 family prefix.
	Families map[string]int64
	// APIKeys is the number of API keys core holds (the identity stage's count).
	APIKeys int
}

// shapedR2LoadExpect reads generator_report.json.
func shapedR2LoadExpect(t *testing.T, path string) shapedR2Expect {
	t.Helper()
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	var doc struct {
		Families []struct {
			Prefix string `json:"prefix"`
			Keys   int64  `json:"keys"`
		} `json:"families"`
		Identity shapedR2IdentityReport `json:"identity_stage"`
	}
	require.NoError(t, json.Unmarshal(raw, &doc))
	e := shapedR2Expect{Families: map[string]int64{}, APIKeys: doc.Identity.Total}
	for _, f := range doc.Families {
		e.Families[f.Prefix] = f.Keys
	}
	require.NotEmpty(t, e.Families, "%s lists no family", path)
	require.NotZero(t, e.APIKeys, "%s has no identity stage count", path)
	return e
}

// shapedR2StaticFindings checks counts and references on the store at dir, in two
// streamed passes (the sets it holds are the operation and activity-entry IDs, not
// the rows).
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
		switch {
		case bytes.HasPrefix(k, []byte("opv3:run:")):
			runs[string(k[len("opv3:run:"):])] = true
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
	opFamilies := []string{
		"opv2:op:", "opv2:state:", "opv2:done:", "opv2:err:", "opv2:log:", "opv2:row:", "opv2:rowix:",
		"opv2:open:", "opv2:act:", "opv3:prog:", "opv3:ckpt:", "opv3:evt:", "opv3:ix:",
	}
	shapedR2Walk(t, dir, func(k, v []byte) {
		switch {
		case bytes.HasPrefix(k, []byte("act:lvl:")), bytes.HasPrefix(k, []byte("act:op:")),
			bytes.HasPrefix(k, []byte("act:src:")), bytes.HasPrefix(k, []byte("act:typ:")):
			if !entries["act:"+string(v)] {
				fd.add("activity index row %q names entry %q, which does not exist", k, "act:"+string(v))
			}
		default:
			for _, p := range opFamilies {
				if !bytes.HasPrefix(k, []byte(p)) {
					continue
				}
				for _, id := range shapedR2ULID.FindAll(k, -1) {
					if !runs[string(id)] {
						fd.add("%s row %q names operation %s, which has no run row", p, k, id)
					}
				}
				break
			}
		}
	})
	return fd.result()
}

// shapedR2AuthKey is the prefix of core's API-key rows.
const shapedR2AuthKey = "c/auth/apikey\x00\x01"

// shapedR2BootFindings boots a copy of the store at src (app.New, then a clean
// Close: the kernel's whole migration and storage open, none of Run's workers)
// and streams both stores in key order, reporting every key that was removed,
// changed or added outside shapedR2BootRewrites.
func shapedR2BootFindings(t *testing.T, src string) []string {
	t.Helper()
	work := t.TempDir()
	shapedR2CopyStore(t, src, work)
	shapedRepointRoot(t, work)
	edit, opt := shapedBootConfig(t, work)
	mod, opts, _ := composedOptions(t, false, r2StoreState(work), edit, nil)
	opt(&opts)
	opts.ProcessDefaults = false
	a, err := app.New(t.Context(), opts, mod)
	require.NoError(t, err, "the boot of a copy of the store")
	require.NoError(t, a.Close(t.Context()))
	Release(mod)

	var fd shapedR2Findings
	prefixes := shapedR2P1Prefixes(t)
	dbA, err := pebble.Open(r2StoreDB(src), &pebble.Options{ReadOnly: true})
	require.NoError(t, err)
	defer func() { require.NoError(t, dbA.Close()) }()
	dbB, err := pebble.Open(r2StoreDB(work), &pebble.Options{ReadOnly: true})
	require.NoError(t, err)
	defer func() { require.NoError(t, dbB.Close()) }()
	ia, err := dbA.NewIter(nil)
	require.NoError(t, err)
	ib, err := dbB.NewIter(nil)
	require.NoError(t, err)
	oka, okb := ia.First(), ib.First()
	famBefore, famAfter := map[string]int64{}, map[string]int64{}
	fam := func(counts map[string]int64, k []byte) {
		if p := shapedR2FamilyOf(prefixes, k); p != "" {
			counts[p]++
		}
	}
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
			fam(famBefore, ia.Key())
			if !shapedR2IsBootRewrite(ia.Key()) {
				fd.add("the boot removed %q", ia.Key())
			}
			oka = ia.Next()
		case c > 0:
			fam(famAfter, ib.Key())
			if !shapedR2IsBootRewrite(ib.Key()) {
				fd.add("the boot added %q", ib.Key())
			}
			okb = ib.Next()
		default:
			fam(famBefore, ia.Key())
			fam(famAfter, ib.Key())
			if !bytes.Equal(ia.Value(), ib.Value()) && !shapedR2IsBootRewrite(ia.Key()) {
				fd.add("the boot changed the value of %q", ia.Key())
			}
			oka, okb = ia.Next(), ib.Next()
		}
	}
	require.NoError(t, ia.Error())
	require.NoError(t, ib.Error())
	require.NoError(t, ia.Close())
	require.NoError(t, ib.Close())
	for p, n := range famBefore {
		if famAfter[p] != n {
			fd.add("family %s held %d keys before the boot and %d after", p, n, famAfter[p])
		}
	}
	return fd.result()
}

// shapedR2Invariants is every invariant over the store at dir.
func shapedR2Invariants(t *testing.T, dir, report string) []string {
	t.Helper()
	exp := shapedR2LoadExpect(t, report)
	found := shapedR2StaticFindings(t, dir, exp)
	if len(found) > 0 {
		return found // a boot of a store already broken proves nothing more
	}
	return shapedR2BootFindings(t, dir)
}

// TestShapedR2Store_ScaleInvariants holds the store at R2STORE_SHAPED_STORE to the
// invariants above, against $R2STORE_SHAPED_OUT/generator_report.json. It runs on
// a copy, so the store the boot-time test measured is left as it was.
func TestShapedR2Store_ScaleInvariants(t *testing.T) {
	src := os.Getenv(shapedR2StoreEnv)
	if src == "" {
		t.Skipf("%s is not set: no R2-shaped store to check", shapedR2StoreEnv)
	}
	out := os.Getenv(shapedR2OutEnv)
	require.NotEmpty(t, out, "%s: where generator_report.json is", shapedR2OutEnv)
	for _, f := range shapedR2Invariants(t, src, filepath.Join(out, shapedR2ReportFile)) {
		t.Error(f)
	}
}

// shapedR2CellGenerate generates the store at the cell's scale into dir with the
// job's own driver, and returns the store and its report.
func shapedR2CellGenerate(t *testing.T) (store, report string) {
	t.Helper()
	root := r2RepoRoot(t)
	dir := t.TempDir()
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

	t.Run("fixture holds the invariants", func(t *testing.T) {
		// The committed fixture itself: the invariants must not reject the store
		// the generator starts from, or they would reject every grown one.
		fixture := copyR2Store(t)
		exp := shapedR2FixtureExpect(t, fixture)
		assert.Empty(t, shapedR2StaticFindings(t, fixture, exp))
		assert.Empty(t, shapedR2BootFindings(t, fixture))
	})

	t.Run("generated store holds the invariants", func(t *testing.T) {
		store, report = shapedR2CellGenerate(t)
		assert.Empty(t, shapedR2Invariants(t, store, report))
	})
	require.NotEmpty(t, store, "no generated store to mutate")

	mutant := func(t *testing.T, name string, edit func(db *pebble.DB), want string) {
		t.Helper()
		work := t.TempDir()
		shapedR2CopyStoreWritable(t, store, work)
		shapedR2EditRows(t, work, edit)
		found := shapedR2StaticFindings(t, work, shapedR2LoadExpect(t, report))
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
			require.NoError(t, db.DeleteRange([]byte("opv2:err:"), []byte("opv2:err:\xff"), pebble.Sync))
		}, "family opv2:err: holds 0 keys")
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
			require.NoError(t, db.DeleteRange([]byte("opv2:err:"), []byte("opv2:err:\xff"), pebble.Sync))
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
		assert.Contains(t, string(out), "opv2:err:")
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
