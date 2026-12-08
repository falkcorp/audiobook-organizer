// file: internal/books/shaped_r2_support_test.go
// version: 0.2.0
// guid: 5d0b7e94-3a61-4c2f-9e18-b47a60d3c5f2
// last-edited: 2026-12-07

package books

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/mediacore/app"
	"github.com/falkcorp/mediacore/storage"
)

// The production-shaped store is the frozen R2 fixture (testdata/r2store, the
// store the R2 release leaves behind) grown to the P1 counts and sizes by
// scripts/r2corpus/shapedr2. It is laid out exactly as the fixture is, db/ beside
// state/, with store_manifest.json beside both; the driver writes its counts-only
// report, generator_report.json, into $R2STORE_SHAPED_OUT (the job's artifact
// directory), not beside the store. This file holds what the shaped-store tests
// (the boot-time measurement and the scale invariants) share, the report's
// checks among them. They depend on the floor-surviving helpers (r2store_fixture_test.go,
// composed_test.go, shapedReady) and on nothing of the cutover or the R0 corpus:
// R3-02e-1 deletes those with the R0 shaped-store job, and these tests stay. The
// store copy, the manifest check and the boot-phase reader are therefore this
// file's own, not production_shaped_test.go's and r2corpus_manifest_test.go's.

const (
	// shapedBuildDir is the directory the R2 fixture's generator built under: the
	// paths the store holds name it (r2StoreBuildDir, which lives in a regen-tagged
	// file this one cannot name).
	shapedBuildDir = "/tmp/r2store-generator"
	// shapedR2StoreManifest is the file list the generator writes beside the store.
	shapedR2StoreManifest = "store_manifest.json"
	// shapedR2ReportFile is the driver's counts-only report
	// (gen_r2_shaped_store.py --report), which the job writes to
	// $R2STORE_SHAPED_OUT/generator_report.json and the cell beside its store.
	// Both the boot-time test (before it boots) and the invariants read it and
	// fail on a store that is not the plan (shapedR2ReportProblems): the scale it
	// was generated at, a family deviation outside shapedR2PinnedDeviations, a
	// c/tasks/ family the tasks stage plans off its target. The invariants also take each family's key count
	// from it and check it against the store.
	shapedR2ReportFile = "generator_report.json"
)

// shapedR2Report is the part of generator_report.json the tests read.
type shapedR2Report struct {
	Scale    float64                `json:"scale"`
	Families []shapedR2ReportFamily `json:"families"`
	Identity shapedR2IdentityReport `json:"identity_stage"`
	// Tasks is the row writer's tasks stage: core's c/tasks/ keyspace, which M4
	// filled from HEAD's operation families, grown to their P1 counts.
	Tasks shapedR2TasksReport `json:"tasks_stage"`
	// InvalidJSON is the driver's count of torn values (open like JSON, do not
	// parse) in the fixture copy before the row writer and in the store after
	// the identity stage.
	InvalidJSON *shapedR2InvalidJSON `json:"invalid_json"`
}

// shapedR2ReportFamily is one family's line of the report.
type shapedR2ReportFamily struct {
	Prefix      string `json:"prefix"`
	Disposition string `json:"disposition"`
	TargetKeys  int64  `json:"target_keys"`
	Keys        int64  `json:"keys"`
	Deviation   int64  `json:"deviation"`
}

// shapedR2TasksReport is the tasks stage's line per c/tasks/ family (keys after
// the identity stage: the driver folds them in as it folds the families').
type shapedR2TasksReport struct {
	Families []shapedR2TaskFamilyLine `json:"families"`
}

// shapedR2TaskFamilyLine is one c/tasks/ family. P1 names the P1 families the stage
// grows it to (their scaled counts summed are its target); empty: the family
// follows the runs the stage clones and has no target of its own.
type shapedR2TaskFamilyLine struct {
	Family     string   `json:"family"`
	P1         []string `json:"p1"`
	TargetKeys int64    `json:"target_keys"`
	Keys       int64    `json:"keys"`
	Deviation  int64    `json:"deviation"`
}

// shapedR2InvalidJSON is the report's torn-value counts, in total and for each
// family that holds any.
type shapedR2InvalidJSON struct {
	Fixture  int64                       `json:"fixture"`
	Store    int64                       `json:"store"`
	Families []shapedR2InvalidJSONFamily `json:"families"`
}

type shapedR2InvalidJSONFamily struct {
	Prefix  string `json:"prefix"`
	Fixture int64  `json:"fixture"`
	Store   int64  `json:"store"`
}

// shapedR2ReadReport reads generator_report.json at path.
func shapedR2ReadReport(t *testing.T, path string) shapedR2Report {
	t.Helper()
	raw, err := os.ReadFile(path)
	require.NoError(t, err, "the driver writes %s (--report)", shapedR2ReportFile)
	var rep shapedR2Report
	require.NoError(t, json.Unmarshal(raw, &rep), path)
	require.NotEmpty(t, rep.Families, "%s lists no family", path)
	return rep
}

// shapedR2PinnedDeviations is, per scale the store is generated at, every family
// whose key count may differ from its scaled P1 target and by how much (target
// less keys, after the identity stage: the driver recomputes it then). Every
// family not listed must land on its target. A deviation that moves, or a new
// one, fails the boot-time test and the invariants until it is understood and
// re-pinned here: it means the store is no longer the one the plan describes.
//
// Scale 1 is the job's full run; the values are the CI artifact's of run
// 46192951886 (head 8bee800d9), recomputed after the stage, and the PR's family
// table. Scale 0.1 is the cell's, from the cell's own driver command
// (gen_r2_shaped_store.py --scale 0.1) on this branch. Two runs, one at each
// scale, agree on what the identity stage adds (one act:debug: entry and its
// three index rows).
//
//   - absent (no R2 writer wrote one, families.go): the whole target is missing;
//   - core (the rows live under c/auth/ and c/rbac/, the identity stage growing
//     the API keys there, counted in identity_stage; and every opv2:/opv3:
//     family, which M4 imported into c/tasks/, where the tasks stage grows them,
//     counted in tasks_stage): nothing under the old prefix, so the whole
//     target;
//   - kept: idx: and setting: have nothing to clone (M4 moved three of the
//     fixture's setting: rows, HEAD's scheduler clocks, into c/tasks/sched);
//   - act:lvl:/act:src:/act:typ: hold one row per activity entry, so they follow
//     the entries, not their own P1 count: at scale 1 they lack the rows of P1's
//     digest entries, which have no template; at 0.1 the fixture's entries
//     (which are never scaled down) put them over. Either way less the one entry
//     the identity stage's boot writes, which also puts act:debug: one over;
//   - at 0.1 the fixture alone already exceeds the scaled target of act:debug:
//     and of act:info: (kept), and nothing is deleted.
var shapedR2PinnedDeviations = map[float64]map[string]int64{
	1: {
		"act:debug:":                     -1,
		"act:digest:":                    154,
		"act:lvl:":                       154,
		"act:src:":                       154,
		"act:typ:":                       154,
		"apikey:":                        584,
		"idx:":                           4826,
		"invite:":                        1,
		"oauthid:":                       1,
		"opv2:act:":                      1,
		"opv2:def:":                      277,
		"opv2:done:":                     23304,
		"opv2:err:":                      54878,
		"opv2:log:":                      43745789,
		"opv2:op:":                       23305,
		"opv2:open:":                     1,
		"opv2:row:":                      141002,
		"opv2:rowix:":                    141002,
		"opv2:state:":                    791,
		"opv2:strike:":                   3622,
		"opv3:ckpt:":                     503,
		"opv3:evt:":                      39942,
		"opv3:ix:def:":                   23305,
		"opv3:ix:done:":                  23304,
		"opv3:ix:state:":                 23305,
		"opv3:meta:":                     1,
		"opv3:prog:":                     23305,
		"opv3:run:":                      23305,
		"role:":                          4,
		"setting:":                       144,
		"setting:repairs_last_apply_op:": 16,
		"setting:repairs_last_completed_plan_op:": 1,
		"setting:repairs_last_plan_op:":           23,
		"u:":                                      4,
	},
	0.1: {
		"act:debug:":                     -21,
		"act:digest:":                    15,
		"act:info:":                      -6,
		"act:lvl:":                       -12,
		"act:src:":                       -12,
		"act:typ:":                       -12,
		"apikey:":                        58,
		"idx:":                           471,
		"invite:":                        1,
		"oauthid:":                       1,
		"opv2:act:":                      1,
		"opv2:def:":                      28,
		"opv2:done:":                     2330,
		"opv2:err:":                      5488,
		"opv2:log:":                      4374579,
		"opv2:op:":                       2331,
		"opv2:open:":                     1,
		"opv2:row:":                      14100,
		"opv2:rowix:":                    14100,
		"opv2:state:":                    79,
		"opv2:strike:":                   362,
		"opv3:ckpt:":                     50,
		"opv3:evt:":                      3994,
		"opv3:ix:def:":                   2331,
		"opv3:ix:done:":                  2330,
		"opv3:ix:state:":                 2331,
		"opv3:meta:":                     1,
		"opv3:prog:":                     2331,
		"opv3:run:":                      2331,
		"role:":                          1,
		"setting:":                       6,
		"setting:repairs_last_apply_op:": 2,
		"setting:repairs_last_completed_plan_op:": 1,
		"setting:repairs_last_plan_op:":           2,
		"u:":                                      1,
	},
}

// shapedR2ReportProblems is every way the report says the store is not the
// plan at scale: generated at another scale, more torn values than the fixture
// holds (a torn row was cloned), a P1 family missing from the report or one it
// names that P1 does not, a family whose target is not P1's count at scale (p1,
// from p1_counts.json, not the report's own figure), a family whose deviation
// is not the pinned one, or a c/tasks/ family the tasks stage plans whose
// target is not its P1 families' at scale or whose keys are not its target.
func shapedR2ReportProblems(rep shapedR2Report, scale float64, p1 map[string]int64) []string {
	var out []string
	if rep.Scale != scale {
		out = append(out, fmt.Sprintf("the store was generated at scale %v, not %v", rep.Scale, scale))
	}
	planned := 0
	for _, f := range rep.Tasks.Families {
		if len(f.P1) == 0 {
			continue
		}
		planned++
		var want int64
		for _, p := range f.P1 {
			n, ok := p1[p]
			if !ok {
				out = append(out, fmt.Sprintf("c/tasks/ family %s is grown to %s, which is not in P1's counts", f.Family, p))
			}
			want += shapedR2ScaledKeys(n, scale)
		}
		if f.TargetKeys != want {
			out = append(out, fmt.Sprintf("c/tasks/ family %s has target %d, but P1's %v at scale %v is %d", f.Family, f.TargetKeys, f.P1, scale, want))
		}
		if f.Keys != f.TargetKeys || f.Deviation != 0 {
			out = append(out, fmt.Sprintf("c/tasks/ family %s holds %d keys against its target %d (deviation %d)", f.Family, f.Keys, f.TargetKeys, f.Deviation))
		}
	}
	if planned == 0 {
		out = append(out, "the report's tasks_stage plans no c/tasks/ family: the operation families were not grown")
	}
	switch ij := rep.InvalidJSON; {
	case ij == nil:
		out = append(out, "the report has no invalid_json count (the driver scans the fixture and the store for torn values)")
	default:
		if ij.Store > ij.Fixture {
			out = append(out, fmt.Sprintf("the store holds %d torn values, the fixture %d: a torn row was cloned", ij.Store, ij.Fixture))
		}
		for _, f := range ij.Families {
			if f.Store > f.Fixture {
				out = append(out, fmt.Sprintf("family %s holds %d torn values, the fixture %d", f.Prefix, f.Store, f.Fixture))
			}
		}
	}
	pinned, ok := shapedR2PinnedDeviations[scale]
	if !ok {
		return append(out, fmt.Sprintf("no deviations are pinned for scale %v (shapedR2PinnedDeviations)", scale))
	}
	seen := map[string]bool{}
	for _, f := range rep.Families {
		seen[f.Prefix] = true
		if n, ok := p1[f.Prefix]; !ok {
			out = append(out, fmt.Sprintf("family %s is in the report but not in P1's counts", f.Prefix))
		} else if want := shapedR2ScaledKeys(n, scale); f.TargetKeys != want {
			out = append(out, fmt.Sprintf("family %s has target %d, but P1's %d at scale %v is %d", f.Prefix, f.TargetKeys, n, scale, want))
		}
		if f.Deviation != f.TargetKeys-f.Keys {
			out = append(out, fmt.Sprintf("family %s: deviation %d is not its target %d less its keys %d", f.Prefix, f.Deviation, f.TargetKeys, f.Keys))
		}
		if want := pinned[f.Prefix]; f.Deviation != want {
			out = append(out, fmt.Sprintf("family %s (%s) deviates from its target %d by %d, pinned %d", f.Prefix, f.Disposition, f.TargetKeys, f.Deviation, want))
		}
	}
	for p := range pinned {
		if !seen[p] {
			out = append(out, fmt.Sprintf("pinned family %s is not in the report", p))
		}
	}
	for p := range p1 {
		if !seen[p] {
			out = append(out, fmt.Sprintf("P1 family %s is not in the report", p))
		}
	}
	sort.Strings(out)
	return out
}

// shapedR2LoadP1 is p1_counts.json's key count per family prefix.
func shapedR2LoadP1(t *testing.T) map[string]int64 {
	t.Helper()
	raw, err := os.ReadFile(shapedR2P1Counts)
	require.NoError(t, err)
	var doc struct {
		Families []struct {
			Prefix string `json:"prefix"`
			Keys   int64  `json:"keys"`
		} `json:"families"`
	}
	require.NoError(t, json.Unmarshal(raw, &doc))
	out := make(map[string]int64, len(doc.Families))
	for _, f := range doc.Families {
		out[f.Prefix] = f.Keys
	}
	require.NotEmpty(t, out, shapedR2P1Counts)
	return out
}

// shapedR2RequireReport fails the test unless the report at path describes the
// plan at scale (shapedR2ReportProblems).
func shapedR2RequireReport(t *testing.T, path string, scale float64) shapedR2Report {
	t.Helper()
	rep := shapedR2ReadReport(t, path)
	if p := shapedR2ReportProblems(rep, scale, shapedR2LoadP1(t)); len(p) > 0 {
		t.Fatalf("%s does not describe the planned store:\n  %s", path, strings.Join(p, "\n  "))
	}
	return rep
}

// shapedBootConfig returns the config edit and options that boot the composition
// on a copy of the shaped store at work as serve boots a store R2 left: on disk,
// the copy's own key, the ABS settings the stored settings say, and the
// directories core config names (playlists, the OpenLibrary dumps, which M2
// moved into core config and which name the generator's build directory)
// pointed at the copy through the environment layer, which outranks the store.
// root_dir has no environment name: R2 leaves it in the settings blob, and the
// booted projection reads it from there (shapedRepointRoot points the blob at
// the copy before the first boot), as in production.
func shapedBootConfig(t *testing.T, work string) (func(*config.Config), func(*app.Options)) {
	t.Helper()
	stateDir := r2StoreState(work)
	key, err := os.ReadFile(database.EncryptionKeyPath(stateDir))
	require.NoError(t, err, "the shaped store holds no settings key")
	playlists := filepath.Join(work, "playlists")
	dumps := filepath.Join(work, "library", "openlibrary-dumps")
	t.Setenv("ABO_BOOKS_PLAYLIST_DIR", playlists)
	t.Setenv("ABO_BOOKS_OPENLIBRARY_DUMP_DIR", dumps)
	edit := func(c *config.Config) {
		c.DatabasePath = r2StoreDB(work)
		c.PlaylistDir = playlists
		c.OpenLibraryDumpDir = dumps
		c.ABSAPIEnabled = true
		c.ABSAuthModes = "jwt"
		c.ABSJWTSecret = "synthetic-shaped-store-secret-0123456789abcdef"
	}
	opt := func(o *app.Options) {
		o.StorageFS = storage.FS{}
		// sandboxStateDirAt wrote a fixed key; the store's secrets are sealed
		// under its own.
		require.NoError(t, os.WriteFile(database.EncryptionKeyPath(stateDir), key, 0o600))
	}
	return edit, opt
}

// shapedRepointRoot rewrites the settings blob's root_dir, which names the
// generator's build directory, to the copy at work. It is done offline, once,
// before the first boot opens the store: the Engine projects the blob before any
// composed-boot hook runs, so a hook's edit would land after the boot had used
// the generator's root. The opener is the one R2 serves a store with
// (StandaloneOptions), so it admits the level the fixture is at.
func shapedRepointRoot(t *testing.T, work string) {
	t.Helper()
	r2StoreSeed(t, work, func(st *database.PebbleStore) {
		s, err := st.GetSetting("config_blob")
		require.NoError(t, err)
		require.NotNil(t, s, "the shaped store holds no settings blob")
		require.Contains(t, s.Value, shapedBuildDir, "the settings blob does not name the generator's build directory")
		require.NoError(t, st.SetSetting("config_blob", strings.ReplaceAll(s.Value, shapedBuildDir, work), s.Type, false))
	})
}

// shapedR2ManifestEntry is one row of store_manifest.json, the list the
// generator writes beside the store: every file but itself, with size and sha256.
type shapedR2ManifestEntry struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// shapedR2VerifyStore asserts that the regular files under dir are exactly
// entries: none missing, none extra, each with the listed size and sha256.
func shapedR2VerifyStore(t *testing.T, dir string, entries []shapedR2ManifestEntry) {
	t.Helper()
	want := make(map[string]shapedR2ManifestEntry, len(entries))
	for _, e := range entries {
		_, dup := want[e.Path]
		require.Falsef(t, dup, "%s listed twice", e.Path)
		want[e.Path] = e
	}
	var onDisk []string
	require.NoError(t, filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		onDisk = append(onDisk, filepath.ToSlash(rel))
		return nil
	}))
	sort.Strings(onDisk)
	seen := make(map[string]bool, len(onDisk))
	for _, rel := range onDisk {
		seen[rel] = true
		e, ok := want[rel]
		if !assert.Truef(t, ok, "%s is on disk but not in the manifest", rel) {
			continue
		}
		path := filepath.Join(dir, filepath.FromSlash(rel))
		info, err := os.Stat(path)
		require.NoError(t, err)
		assert.Equalf(t, e.Size, info.Size(), "%s size", rel)
		f, err := os.Open(path)
		require.NoError(t, err)
		h := sha256.New()
		_, err = io.Copy(h, f)
		require.NoError(t, errors.Join(err, f.Close()))
		assert.Equalf(t, e.SHA256, hex.EncodeToString(h.Sum(nil)), "%s sha256", rel)
	}
	for path := range want {
		assert.Truef(t, seen[path], "%s is in the manifest but not on disk", path)
	}
}

// shapedR2CopyStore copies the generated store at src into dst for a boot,
// without store_manifest.json (the manifest lists every file except itself, so a
// copy holding it would not match). Pebble never rewrites a table in place, so
// tables (.sst, .blob) are hard linked when the filesystem allows it: a
// production-sized store is copied once, not once per copy. Every other file
// (WAL, MANIFEST, OPTIONS, the settings key, the search index) is a real copy a
// boot may write to. The state directory and the key files take the modes a
// serving install has: core refuses a keyring or key file others can read.
func shapedR2CopyStore(t *testing.T, src, dst string) {
	t.Helper()
	require.NoError(t, filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if rel == shapedR2StoreManifest || !d.Type().IsRegular() {
			return nil
		}
		if ext := filepath.Ext(rel); ext == ".sst" || ext == ".blob" {
			if os.Link(path, target) == nil {
				return nil
			}
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			_ = out.Close()
			return err
		}
		return out.Close()
	}))
	state := r2StoreState(dst)
	require.NoError(t, os.Chmod(state, 0o700))
	for _, name := range []string{".encryption_key", "secrets.keyring"} {
		require.NoError(t, os.Chmod(filepath.Join(state, name), 0o600))
	}
}

// shapedR2Phase is one sample of <namespace>_kernel_boot_phase_seconds: step ""
// is the phase total, any other step is one migration step inside the phase.
type shapedR2Phase struct {
	Phase   string  `json:"phase"`
	Step    string  `json:"step"`
	Seconds float64 `json:"seconds"`
}

// shapedR2Boot is one measured boot of the shaped store: what it is, where its
// clock stopped, the seconds to there and its kernel_boot_phase_seconds samples.
type shapedR2Boot struct {
	Name       string          `json:"name"`
	MeasuredTo string          `json:"measured_to"`
	Seconds    float64         `json:"seconds"`
	Phases     []shapedR2Phase `json:"phases"`
	// GapFillStrip is what the gap-fill strip did in this boot; set on the
	// upgrade boot only (shapedR2RunStrip).
	GapFillStrip *shapedR2Strip `json:"gap_fill_strip,omitempty"`
}

// shapedR2Strip is what the gap-fill strip did in the upgrade boot: it ran
// (stripped config.yaml, or found nothing to strip), or it was not exercised,
// which says why and what the store lacks for it to run.
type shapedR2Strip struct {
	Exercised    bool   `json:"exercised"`
	Result       string `json:"result"`
	FixtureLacks string `json:"fixture_lacks,omitempty"`
}

// shapedR2StripNotExercised is the summary line for a strip that did not run.
func shapedR2StripNotExercised(s *shapedR2Strip) string {
	return fmt.Sprintf("gap-fill strip not exercised in the %s: %s; the store lacks %s", shapedR2UpgradeBootName, s.Result, s.FixtureLacks)
}

// The two boots boot_time.json names. The upgrade boot is the first boot of the
// grown R2 store by the current build, so any migration this build has pending
// for it, books' or core's own, runs inside it (on today's fixture the plan is
// empty: M3 to M6 are topped-up done records): the identity stage (TestShapedR2Identity_Mint)
// is that boot, and it is measured there. The second boot is the boot-time
// test's own, a full run to ready on a copy of the store the stage left.
const (
	shapedR2UpgradeBootName = "upgrade boot (identity stage)"
	shapedR2SecondBootName  = "second boot"
	// The stage builds the composition and runs books' boot repairs as the
	// repairs start hook does, but never runs the app (Run starts the
	// schedulers, whose maintenance would rewrite the generated rows), so its
	// clock stops when those have returned. That is every migration and repair a
	// first boot of this build does to the store. The other start hooks (the
	// operations registry's recovery sweep, the schedulers) first run in the
	// second boot, which is held to the same limit and checked by the boot
	// invariant (shapedR2BootFindings).
	shapedR2UpgradeMeasuredTo = "built and repaired: app.New and Attach returned (storage open, every migration, Register), then books' boot repairs (the gap-fill strip, run or refused as gap_fill_strip says, the open-time repairs, the opv3 reconcile, which finds no HEAD run after M4); the other start hooks first run in the second boot"
	shapedR2SecondMeasuredTo  = `"ready":true on /health`
)

// shapedR2BootTime is boot_time.json: the upgrade boot, the second boot, and
// the limit both are held to (a default deploy's ready wait, shapedR2DeployReadyWait). The
// limit is the gate's threshold, and it applies to the upgrade boot first,
// because that is where the R3 upgrade's migrations run.
type shapedR2BootTime struct {
	UpgradeBoot  shapedR2Boot `json:"upgrade_boot"`
	SecondBoot   shapedR2Boot `json:"second_boot"`
	LimitSeconds float64      `json:"limit_seconds"`
	// NotExercised names each part of the upgrade the measured boots did not
	// do on this store, with why (shapedR2StripNotExercised): the numbers above
	// do not include it.
	NotExercised []string `json:"not_exercised,omitempty"`
}

// shapedR2BootPhases is every kernel_boot_phase_seconds sample the app serves,
// in phase order then step order.
func shapedR2BootPhases(t *testing.T, a *app.App) []shapedR2Phase {
	t.Helper()
	mfs, err := a.Metrics().Gatherer().Gather()
	require.NoError(t, err)
	var out []shapedR2Phase
	for _, mf := range mfs {
		if !strings.HasSuffix(mf.GetName(), "_kernel_boot_phase_seconds") {
			continue
		}
		for _, m := range mf.GetMetric() {
			var p shapedR2Phase
			for _, l := range m.GetLabel() {
				switch l.GetName() {
				case "phase":
					p.Phase = l.GetValue()
				case "step":
					p.Step = l.GetValue()
				}
			}
			p.Seconds = m.GetGauge().GetValue()
			out = append(out, p)
		}
	}
	slices.SortFunc(out, func(a, b shapedR2Phase) int {
		if c := strings.Compare(a.Phase, b.Phase); c != 0 {
			return c
		}
		return strings.Compare(a.Step, b.Step)
	})
	return out
}

// TestShapedR2ReportProblems pins what the report check refuses: a report that
// lands on the pinned table at its scale passes, and each way a store can be
// smaller or other than the plan fails.
func TestShapedR2ReportProblems(t *testing.T) {
	p1 := map[string]int64{"act:change:": 43_745_789}
	for p := range shapedR2PinnedDeviations[1] {
		p1[p] = 10_000
	}
	plan := func() shapedR2Report {
		var rep shapedR2Report
		rep.Scale = 1
		add := func(prefix string, target, dev int64) {
			rep.Families = append(rep.Families, shapedR2ReportFamily{Prefix: prefix, Disposition: "grow", TargetKeys: target, Keys: target - dev, Deviation: dev})
		}
		for p, dev := range shapedR2PinnedDeviations[1] {
			add(p, 10_000, dev)
		}
		add("act:change:", 43_745_789, 0)
		rep.Tasks.Families = []shapedR2TaskFamilyLine{
			{Family: "c/tasks/page/log", P1: []string{"act:change:"}, TargetKeys: 43_745_789, Keys: 43_745_789},
			{Family: "c/tasks/ckpt", Keys: 77},
		}
		rep.InvalidJSON = &shapedR2InvalidJSON{Fixture: 1, Store: 1,
			Families: []shapedR2InvalidJSONFamily{{Prefix: "c/tasks/run", Fixture: 1, Store: 1}}}
		return rep
	}
	assert.Empty(t, shapedR2ReportProblems(plan(), 1, p1))

	for name, c := range map[string]struct {
		edit func(*shapedR2Report)
		want string
	}{
		"generated at the cell's scale": {func(r *shapedR2Report) { r.Scale = 0.1 }, "generated at scale 0.1, not 1"},
		"a tasks family short of its target": {func(r *shapedR2Report) {
			r.Tasks.Families[0].Keys, r.Tasks.Families[0].Deviation = 43_745_000, 789
		}, "c/tasks/ family c/tasks/page/log holds 43745000 keys against its target 43745789 (deviation 789)"},
		"a tasks target that is not P1's at the scale": {func(r *shapedR2Report) {
			r.Tasks.Families[0].TargetKeys, r.Tasks.Families[0].Keys = 4_374_579, 4_374_579
		}, "c/tasks/ family c/tasks/page/log has target 4374579, but P1's [act:change:] at scale 1 is 43745789"},
		"no tasks stage": {func(r *shapedR2Report) { r.Tasks.Families = nil }, "plans no c/tasks/ family"},
		"a cloned torn row": {func(r *shapedR2Report) {
			r.InvalidJSON.Store, r.InvalidJSON.Families[0].Store = 5, 5
		}, "family c/tasks/run holds 5 torn values, the fixture 1"},
		"no torn-value count": {func(r *shapedR2Report) { r.InvalidJSON = nil }, "no invalid_json count"},
		"an unpinned family short": {func(r *shapedR2Report) {
			f := &r.Families[len(r.Families)-1]
			f.Keys, f.Deviation = f.Keys-1000, 1000
		}, "act:change: (grow) deviates from its target 43745789 by 1000, pinned 0"},
		"a pinned family moved": {func(r *shapedR2Report) {
			for i := range r.Families {
				if r.Families[i].Prefix == "idx:" {
					r.Families[i].Keys--
					r.Families[i].Deviation++
				}
			}
		}, "family idx: (grow) deviates from its target 10000 by 4827, pinned 4826"},
		"a deviation not recomputed after the stage": {func(r *shapedR2Report) {
			f := &r.Families[len(r.Families)-1]
			f.Keys++
		}, "deviation 0 is not its target 43745789 less its keys 43745790"},
		"a pinned family missing from the report": {func(r *shapedR2Report) {
			for i := range r.Families {
				if r.Families[i].Prefix == "opv2:strike:" {
					r.Families = append(r.Families[:i], r.Families[i+1:]...)
					return
				}
			}
		}, "pinned family opv2:strike: is not in the report"},
		"an unpinned P1 family missing from the report": {func(r *shapedR2Report) {
			r.Families = r.Families[:len(r.Families)-1]
		}, "P1 family act:change: is not in the report"},
		"a target that is not P1's at the scale": {func(r *shapedR2Report) {
			f := &r.Families[len(r.Families)-1]
			f.TargetKeys, f.Keys = 4_374_579, 4_374_579
		}, "family act:change: has target 4374579, but P1's 43745789 at scale 1 is 43745789"},
		"a family P1 does not have": {func(r *shapedR2Report) {
			r.Families = append(r.Families, shapedR2ReportFamily{Prefix: "joker:", Disposition: "grow", TargetKeys: 5, Keys: 5})
		}, "family joker: is in the report but not in P1's counts"},
	} {
		rep := plan()
		c.edit(&rep)
		p := shapedR2ReportProblems(rep, 1, p1)
		if !assert.NotEmptyf(t, p, "%s: accepted", name) {
			continue
		}
		assert.Containsf(t, strings.Join(p, "\n"), c.want, name)
	}
	assert.Contains(t, strings.Join(shapedR2ReportProblems(plan(), 0.5, p1), "\n"), "no deviations are pinned for scale 0.5")
}
