// file: internal/books/shaped_r2_identity_test.go
// guid: 91c7d3e8-5b2a-4f60-8d14-a3e90b6c7f25

package books

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/books/flipshape"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	coreauth "github.com/falkcorp/mediacore/auth"
	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/storage"
)

// The identity stage of the R2-shaped store. The R2 cutover moved every identity
// row out of books' keyspace into core's c/auth/, so the row writer
// (scripts/r2corpus/shapedr2) finds no apikey: row to clone and never writes under
// c/. The API-key family is nonetheless the one identity family P1 holds at scale
// (584 keys), and a boot of the R3 build reads every one of them. This stage grows
// it the way core grows it: it boots the composition on the generated store, takes
// the Admin handle core gives a module (the tap the guest-policy tests use) and
// mints each key through AdminCreateAPIKey, as the principal gpAdminCtx builds
// for a real administrator of the store. The token, its SHA-256 hash, the hash
// index, the per-user index and the audit record are core's own, so every key has
// its own token and every index stays consistent. Nothing is written raw.
//
// The keys copy the fixture's: each new key takes its owner, scope set, status and
// lifetime from one of the fixture's keys in turn (so the spread of scopes and
// expiries is the fixture's), and a Batman gadget name. Keys are minted by the
// current build's writer; the fixture's own c/auth rows stay the reference for the
// R2 format. After R3-02e-1 the generator runs on R3 code, and that is the
// intended state, not a gap.
//
// The stage's boot is the upgrade boot: the first boot of the grown R2 store by
// the current build, so every pending migration, books' and core's own, runs in
// it. The stage measures it (phase samples, and the seconds until the build has
// returned) and records it in its report, which the driver folds into
// generator_report.json; TestProductionShapedStoreR2_BootTime holds it to the
// gate's limit and writes it to boot_time.json beside the second boot. The stage
// also checks itself (shapedR2StageFindings): against a hard-linked copy taken
// before it boots, it may only add its minted keys and the families
// shapedR2StageAppended names, so whatever the upgrade's migrations do to the
// generated store is seen, not folded silently into the baseline. The boot writes
// core's own boot records (the epoch among them), so the stage runs before the
// generator writes store_manifest.json and the scale invariants' baseline.

const (
	// shapedR2IdentityStoreEnv is the generated store, written in place; unset
	// skips the stage.
	shapedR2IdentityStoreEnv = "R2STORE_SHAPED_IDENTITY_STORE"
	// shapedR2IdentityScaleEnv is the generator's --scale (default 1).
	shapedR2IdentityScaleEnv = "R2STORE_SHAPED_IDENTITY_SCALE"
	// shapedR2IdentityOutEnv is the file the stage writes its counts to.
	shapedR2IdentityOutEnv = "R2STORE_SHAPED_IDENTITY_OUT"
	// shapedR2P1Counts is the owner's recorded P1 counts, the file the row writer reads.
	shapedR2P1Counts = "testdata/r2corpus/p1_counts.json"
	// shapedR2APIKeyFamily is P1's name for the API-key family.
	shapedR2APIKeyFamily = "apikey:"
)

// shapedR2IdentityReport is what the stage records: counts only.
type shapedR2IdentityReport struct {
	Family  string `json:"family"`
	P1Keys  int64  `json:"p1_keys"`
	Target  int64  `json:"target_keys"`
	Had     int    `json:"fixture_keys"`
	Minted  int    `json:"minted_keys"`
	Revoked int    `json:"minted_revoked"`
	Total   int    `json:"keys"`
	Owners  int    `json:"owners"`
	// UpgradeBoot is the stage's boot, measured: see shapedR2BootTime.
	UpgradeBoot *shapedR2Boot `json:"upgrade_boot"`
}

// shapedR2P1Keys reads the P1 key count of family prefix from p1_counts.json.
func shapedR2P1Keys(t *testing.T, prefix string) int64 {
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
	for _, f := range doc.Families {
		if f.Prefix == prefix {
			return f.Keys
		}
	}
	t.Fatalf("%s names no family %q", shapedR2P1Counts, prefix)
	return 0
}

// shapedR2ScaledKeys is the row writer's scaled(): P1's keys at scale, never below one.
func shapedR2ScaledKeys(p1 int64, scale float64) int64 {
	if scale == 1 || p1 == 0 {
		return p1
	}
	return max(1, int64(math.Round(float64(p1)*scale)))
}

// shapedR2GadgetNames are the label stems of minted keys.
var shapedR2GadgetNames = []string{
	"batarang", "grapnel", "batmobile", "utility-belt", "cowl-radio", "batwing",
	"bat-signal", "smoke-pellet", "cape-glider", "batcomputer", "shark-repellent", "batcycle",
}

// TestShapedR2Identity_Mint grows the API-key family of the store at
// R2STORE_SHAPED_IDENTITY_STORE to P1's count at the given scale, through core.
func TestShapedR2Identity_Mint(t *testing.T) {
	store := os.Getenv(shapedR2IdentityStoreEnv)
	if store == "" {
		t.Skipf("%s is not set: no generated store to grow (scripts/r2corpus/gen_r2_shaped_store.py runs this stage)", shapedR2IdentityStoreEnv)
	}
	scale := 1.0
	if v := os.Getenv(shapedR2IdentityScaleEnv); v != "" {
		var err error
		scale, err = strconv.ParseFloat(v, 64)
		require.NoError(t, err, shapedR2IdentityScaleEnv)
		require.Greater(t, scale, 0.0)
	}
	p1 := shapedR2P1Keys(t, shapedR2APIKeyFamily)
	target := shapedR2ScaledKeys(p1, scale)

	// Nothing may have opened the store with this build yet: the stage's boot is
	// the upgrade boot only if it is the first open that migrates.
	shapedR2RequireUnopened(t, store)

	// The settings blob names the generator's build directory; the boot must see
	// the store's own. It is pointed back afterwards, so the measured boot's copy
	// (which points it at itself) finds what it expects. Both rewrites are raw
	// (shapedR2RepointRaw), not shapedRepointRoot: that opens the store with this
	// build's standalone opener, which would run the migrations and the open-time
	// repairs before the clock and before the copy below.
	shapedR2RepointRaw(t, store, shapedBuildDir, store)

	// The store as the upgrade boot finds it, for shapedR2StageFindings: a copy
	// beside the store, so its tables are hard links on the same filesystem
	// (Pebble never rewrites a table file, so the copy costs only what the
	// stage's compactions retire while it holds them).
	before := filepath.Clean(store) + ".before-identity-stage"
	_, err := os.Stat(before)
	require.Truef(t, os.IsNotExist(err), "%s exists: a stage that did not clean up, or a store directory not this stage's", before)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(before)) })
	shapedR2CopyStore(t, store, before)

	var rep shapedR2IdentityReport
	// The composition is built (core's storage open, every migration, Register)
	// and books' boot repairs run as its repairs start hook runs them, but it is
	// never Run: Run starts the schedulers and maintenance, and the activity
	// compaction and retention they run would rewrite the rows the generator just
	// wrote. A subtest, so the cleanup that closes the store has run when the next
	// step opens it.
	t.Run("mint", func(t *testing.T) {
		edit, opt := shapedBootConfig(t, store)
		tap := &gpTap{}
		start := time.Now()
		c := bootComposedWith(t, false, r2StoreState(store), edit, nil, opt,
			func(m module.Module) module.Module { return gpTapModule{Module: m, tap: tap} })
		// The upgrade work the repairs hook does at start (booksModule.startRepairs):
		// the gap-fill strip, then RunBootRepairs (the open-time repairs and the
		// opv3 reconcile). Inside the clock and before the diff, so the upgrade
		// boot holds it and shapedR2StageFindings sees what it writes. The strip
		// either runs or is refused for the one reason the fixture is known to
		// give it, and the boot record names which (shapedR2RunStrip).
		strip := shapedR2RunStrip(t, c.mod, store)
		require.NoError(t, c.store.RunBootRepairs(t.Context()))
		built := time.Since(start).Seconds()
		phases := shapedR2BootPhases(t, c.app)
		require.Truef(t, slices.ContainsFunc(phases, func(p shapedR2Phase) bool { return p.Phase == "P4b" }),
			"the upgrade boot has no P4b sample on kernel_boot_phase_seconds: %v", phases)
		t.Logf("%s built in %.1fs, %d phase samples", shapedR2UpgradeBootName, built, len(phases))
		admin := tap.adminHandle()
		require.NotNil(t, admin, "core handed books no Admin handle")
		rep = mintShapedR2Keys(t, admin, p1, target)
		rep.UpgradeBoot = &shapedR2Boot{Name: shapedR2UpgradeBootName, MeasuredTo: shapedR2UpgradeMeasuredTo, Seconds: built, Phases: phases, GapFillStrip: strip}
	})
	if t.Failed() {
		t.FailNow()
	}

	// The store is closed (the subtest's cleanups ran). Before config_blob is
	// pointed back, so the setting compares equal to the copy's.
	for _, f := range shapedR2StageFindings(t, before, store, rep.Minted) {
		t.Error(f)
	}
	if t.Failed() {
		t.FailNow()
	}

	// Back to the generator's build directory, raw like the way there: an opener
	// here would run the open-time repairs again after the diff.
	shapedR2RepointRaw(t, store, store, shapedBuildDir)

	t.Logf("identity stage: %d keys had, %d minted (%d revoked), %d now, target %d, P1 %d, over %d owners", rep.Had, rep.Minted, rep.Revoked, rep.Total, rep.Target, rep.P1Keys, rep.Owners)
	if out := os.Getenv(shapedR2IdentityOutEnv); out != "" {
		doc, err := json.MarshalIndent(rep, "", "  ")
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll(filepath.Dir(out), 0o755))
		require.NoError(t, os.WriteFile(out, append(doc, '\n'), 0o644))
	}
}

// mintShapedR2Keys mints keys until the store holds target, as a real
// administrator of it, and reports what it did. The count is bounded by P1's
// 584 keys, so one commit per key is the whole stage's cost (core commits each
// with the audit record in one Sync batch); it is not a library-scale loop.
func mintShapedR2Keys(t *testing.T, admin coreauth.Admin, p1, target int64) shapedR2IdentityReport {
	t.Helper()
	// The administrator: a principal bound for any id lists the users (the
	// listing checks the permission set), and the first active admin is the actor.
	ctx := gpAdminCtx(context.Background(), "shaped-r2-identity-stage")
	var actorID coreauth.UserID
	for u, err := range admin.AdminUsers(ctx, coreauth.UserFilter{Status: coreauth.StatusActive, Role: "admin"}) {
		require.NoError(t, err)
		actorID = u.ID
		break
	}
	require.NotEmpty(t, actorID, "the store holds no active administrator to mint as")
	ctx = gpAdminCtx(context.Background(), string(actorID))
	actor, ok := coreauth.PrincipalFrom(ctx)
	require.True(t, ok)

	var templates []*coreauth.APIKey
	for k, err := range admin.AdminAPIKeys(ctx, actor, true) {
		require.NoError(t, err)
		templates = append(templates, k)
	}
	require.NotEmpty(t, templates, "the fixture holds no API key to take the spread from")
	rep := shapedR2IdentityReport{Family: shapedR2APIKeyFamily, P1Keys: p1, Target: target, Had: len(templates)}
	owners := map[coreauth.UserID]bool{}
	for _, k := range templates {
		owners[k.Owner] = true
	}

	for i := 0; int64(len(templates))+int64(rep.Minted) < target; i++ {
		tpl := templates[i%len(templates)]
		spec := coreauth.KeySpec{
			Owner:       tpl.Owner,
			Name:        fmt.Sprintf("%s-%04d", shapedR2GadgetNames[i%len(shapedR2GadgetNames)], i+1),
			Description: "synthetic key of the R2-shaped store",
			Scopes:      tpl.Scopes,
			ExpiresIn:   tpl.ExpiresAt.Sub(tpl.CreatedAt),
		}
		if spec.ExpiresIn <= 0 { // a revoked template may carry no usable lifetime
			spec.ExpiresIn = 0
		}
		_, k, err := admin.AdminCreateAPIKey(ctx, actor, spec)
		require.NoErrorf(t, err, "minting key %d (owner %s)", i+1, tpl.Owner)
		if tpl.Status == coreauth.KeyRevoked {
			require.NoError(t, admin.AdminRevokeAPIKey(ctx, actor, k.ID))
			rep.Revoked++
		}
		owners[k.Owner] = true
		rep.Minted++
	}
	rep.Owners = len(owners)

	n := 0
	for _, err := range admin.AdminAPIKeys(ctx, actor, true) {
		require.NoError(t, err)
		n++
	}
	rep.Total = n
	require.Equal(t, int64(max(target, int64(rep.Had))), int64(n), "the store holds the wrong number of API keys after the stage")
	return rep
}

// shapedR2RepointRaw rewrites, in the closed store under dir, every path that
// names from to name to instead, with raw Pebble. The paths are where the store
// keeps them: the settings blob (setting:config_blob, the plain JSON Setting
// envelope database.PebbleStore.SetSetting writes) while a build that has not
// drained it wrote the store, and the core config rows (c/config/) the cutover
// moved them into: core.library.roots, which M6 builds from the blob's root_dir
// (F7-09), and M2's directory keys (modules.books.playlist.dir and the rest). No
// opener runs, so no migration, checkpoint or repair does. Neither is ever a
// secret (the blob would be encrypted; a secret lives under c/secrets/).
func shapedR2RepointRaw(t *testing.T, dir, from, to string) {
	t.Helper()
	// No FormatMajorVersion: the store keeps the format it has, so this write
	// ratchets nothing the upgrade boot should do.
	db, err := pebble.Open(r2StoreDB(dir), &pebble.Options{})
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	// A config row's value is JSON: the replacement is a JSON string's body.
	quoted, err := json.Marshal(to)
	require.NoError(t, err)
	toJSON := []byte(strings.Trim(string(quoted), `"`))
	fromJSON, err := json.Marshal(from)
	require.NoError(t, err)
	fromBody := []byte(strings.Trim(string(fromJSON), `"`))
	b := db.NewBatch()
	n := 0
	key := []byte("setting:config_blob")
	if raw, closer, err := db.Get(key); err == nil {
		var s database.Setting
		err = json.Unmarshal(raw, &s)
		require.NoError(t, closer.Close())
		require.NoError(t, err, "setting:config_blob is not a Setting envelope")
		require.False(t, s.IsSecret, "setting:config_blob is stored encrypted: a raw rewrite cannot repoint it")
		if strings.Contains(s.Value, from) {
			s.Value = strings.ReplaceAll(s.Value, from, to)
			out, err := json.Marshal(s)
			require.NoError(t, err)
			require.NoError(t, b.Set(key, out, nil))
			n++
		}
	} else {
		require.ErrorIs(t, err, pebble.ErrNotFound)
	}
	it, err := db.NewIter(&pebble.IterOptions{LowerBound: []byte("c/config/"), UpperBound: []byte("c/config0")})
	require.NoError(t, err)
	for it.First(); it.Valid(); it.Next() {
		if !bytes.Contains(it.Value(), fromBody) {
			continue
		}
		require.NoError(t, b.Set(bytes.Clone(it.Key()), bytes.ReplaceAll(it.Value(), fromBody, toJSON), nil))
		n++
	}
	require.NoError(t, it.Close())
	require.Positivef(t, n, "the store names %s in neither the settings blob nor a config row", from)
	require.NoError(t, b.Commit(pebble.Sync))
}

// shapedR2RequireUnopened fails unless the store under dir has never been opened
// by this build's storage layer (shapedR2UnopenedProblems).
func shapedR2RequireUnopened(t *testing.T, dir string) {
	t.Helper()
	problems := shapedR2UnopenedProblems(t, dir)
	for _, p := range problems {
		t.Error(p)
	}
	if len(problems) > 0 {
		t.FailNow()
	}
}

// shapedR2UnopenedProblems says how the store under dir shows an open by this
// build's storage layer, the fixture under testdata being the store as no build
// of this tree has opened it:
//   - core's store generation row (c/storage/epoch) names the directory the
//     fixture was generated in, and every open of a copy elsewhere rewrites it
//     with the copy's directory identity (storage.readEpoch, written at step 9),
//     whether or not the boot migrates or checkpoints. On the fixture this build
//     plans no migration and takes no checkpoint, so this row is the one trace a
//     standalone open leaves (TestShapedR2UnopenedProblems);
//   - db/ holds the fixture's files and no other (a boot adds db/backups, a
//     checkpoint its pointer and .mediacore-checkpoints);
//   - the storage level and format records are the fixture's, byte for byte (a
//     migration or a ratchet rewrites them).
//
// The raw row writer, the raw repoint and the driver's scans touch none of
// these.
func shapedR2UnopenedProblems(t *testing.T, dir string) []string {
	t.Helper()
	fixture := filepath.FromSlash(r2StoreDirRel)
	var problems []string
	names := func(d string) []string {
		es, err := os.ReadDir(d)
		require.NoError(t, err)
		var out []string
		for _, e := range es {
			out = append(out, e.Name())
		}
		return out
	}
	if want, got := names(filepath.Join(fixture, "db")), names(filepath.Join(dir, "db")); !slices.Equal(want, got) {
		problems = append(problems, fmt.Sprintf("%s/db holds %v, the fixture's %v: something opened the store before the upgrade boot", dir, got, want))
	}
	for _, f := range []string{"audiobooks.pebble.storage-levels", "audiobooks.pebble.storage-format"} {
		want, err := os.ReadFile(filepath.Join(fixture, "db", f))
		require.NoError(t, err)
		got, err := os.ReadFile(filepath.Join(dir, "db", f))
		require.NoError(t, err)
		if !bytes.Equal(want, got) {
			problems = append(problems, fmt.Sprintf("%s changed since the fixture: an opener migrated or ratcheted the store before the upgrade boot", f))
		}
	}
	if want, got := shapedR2EpochRow(t, fixture), shapedR2EpochRow(t, dir); !bytes.Equal(want, got) {
		problems = append(problems, "core's store generation row is not the fixture's: this build's storage layer opened the store before the upgrade boot")
	}
	return problems
}

// shapedR2EpochRowKey is core's store generation row, c/storage/epoch.
var shapedR2EpochRowKey = []byte("c/storage/epoch\x00\x01")

// shapedR2EpochRow reads the store generation row of the store under dir with
// Pebble read-only, which writes nothing.
func shapedR2EpochRow(t *testing.T, dir string) []byte {
	t.Helper()
	db, err := pebble.Open(r2StoreDB(dir), &pebble.Options{ReadOnly: true})
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	v, closer, err := db.Get(shapedR2EpochRowKey)
	require.NoErrorf(t, err, "%s holds no store generation row", dir)
	defer func() { require.NoError(t, closer.Close()) }()
	return bytes.Clone(v)
}

// shapedR2StripFixtureLacks is what the store would need for the gap-fill strip
// to run in the upgrade boot. The strip writes config.yaml only once the latest
// checkpoint (the one <db>.migration-checkpoint names) holds the file byte for
// byte (checkpointGuard). testdata/r2store keeps neither the pointer nor the
// checkpoint the R2 build's upgrade took (r2StoreKept drops them), and this
// build takes none of its own on the fixture: its migration plan is empty (M3 to
// M6 are topped-up done records), so storage.Prepare has nothing to checkpoint
// for. Filed in TODO.md as R2-SHAPED-STRIP-NOT-EXERCISED.
const shapedR2StripFixtureLacks = "the R2 upgrade's checkpoint pointer and its pre-migration checkpoint holding config.yaml (testdata/r2store keeps neither), and this build takes no checkpoint of its own on the fixture because its migration plan is empty"

// shapedR2RunStrip runs the gap-fill strip as the repairs hook does
// (booksModule.stripGapFill) and returns what it did. The store must be one the
// strip applies to (the flip declared, the Facade bound, the storage admin
// attached, M2a committed), or stripGapFill returns nil having done nothing and
// the record would claim a run that did not happen. The one failure accepted is
// the checkpoint guard's refusal with no checkpoint pointer at all, which is what
// the fixture gives it (shapedR2StripFixtureLacks); the record then says the
// strip was not exercised, in its own field, and the boot-time test and the
// driver's summary repeat it. Any other failure is red: in serve it would leave
// the boot degraded, and a gate that passes over a degraded boot measures a boot
// production would not accept.
func shapedR2RunStrip(t *testing.T, mod *booksModule, dir string) *shapedR2Strip {
	t.Helper()
	require.True(t, mod.declaresFlip(), "the upgrade boot does not declare the flip: the strip would not run")
	require.NotNil(t, mod.gapFillIn.Load(), "the upgrade boot bound no Facade: the strip would not run")
	admin := mod.storageAdmin.Load()
	require.NotNil(t, admin, "the upgrade boot attached no storage admin: the strip would not run")
	done, err := admin.DataMigrationDone(t.Context(), flipshape.ConfigCutoverID)
	require.NoError(t, err)
	require.True(t, done, "M2a has not committed on the store: the strip would not run, and the store is not R2-shaped")

	abs, err := filepath.Abs(r2StoreDB(dir))
	require.NoError(t, err)
	cfg := gapFillPath(abs)
	before, err := os.ReadFile(cfg)
	require.NoError(t, err, "the store holds no config.yaml beside the database")
	cps, err := storage.CheckpointsOf(storage.FS{}, abs, "", nil)
	require.NoError(t, err)
	_, pointer, err := cps.Latest()
	require.NoError(t, err)

	stripErr := mod.stripGapFill(t.Context())
	after, err := os.ReadFile(cfg)
	require.NoError(t, err)
	switch {
	case stripErr == nil && bytes.Equal(before, after):
		return &shapedR2Strip{Exercised: true, Result: "ran: config.yaml held nothing to strip"}
	case stripErr == nil:
		return &shapedR2Strip{Exercised: true, Result: "ran: config.yaml stripped"}
	}
	require.Falsef(t, pointer, "the gap-fill strip failed with a checkpoint pointer present: %v", stripErr)
	require.ErrorIsf(t, stripErr, errStripUnguarded, "the gap-fill strip failed other than by its checkpoint guard: %v", stripErr)
	require.Equal(t, string(before), string(after), "the refused gap-fill strip changed config.yaml")
	return &shapedR2Strip{Exercised: false, Result: "not exercised: " + stripErr.Error(), FixtureLacks: shapedR2StripFixtureLacks}
}

// TestShapedR2UnopenedProblems pins the B-1 guard on the fixture: a copy no
// build opened passes, and a copy opened once by this build's standalone opener
// (what the stage did before 88e2dadfb) fails, by its store generation row. On
// the fixture that open migrates nothing and takes no checkpoint, so the layout
// and level checks alone would pass it.
func TestShapedR2UnopenedProblems(t *testing.T) {
	clean := copyR2Store(t)
	require.Empty(t, shapedR2UnopenedProblems(t, clean))

	opened := copyR2Store(t)
	r2StoreSeed(t, opened, func(*database.PebbleStore) {})
	problems := shapedR2UnopenedProblems(t, opened)
	require.Len(t, problems, 1, "%v", problems)
	require.Contains(t, problems[0], "store generation row")
}

// TestShapedR2RunStrip_Fixture pins what the gap-fill strip does on the fixture
// as the stage's upgrade boot runs it: refused by its checkpoint guard for want
// of any checkpoint, recorded as not exercised with what the store lacks, and
// config.yaml left as it was. When the fixture carries what the strip needs
// (TODO.md, R2-SHAPED-STRIP-NOT-EXERCISED) this test fails and the
// stage's record says the strip ran: change it then.
func TestShapedR2RunStrip_Fixture(t *testing.T) {
	work := copyR2Store(t)
	edit, opt := r2StoreBootConfig(t, work)
	c := bootComposedWith(t, false, r2StoreState(work), edit, nil, opt)
	got := shapedR2RunStrip(t, c.mod, work)
	require.False(t, got.Exercised, "the strip ran on the fixture: %s", got.Result)
	require.Equal(t, shapedR2StripFixtureLacks, got.FixtureLacks)
	require.Contains(t, got.Result, "no pre-migration checkpoint holds config.yaml")
	require.Contains(t, shapedR2StripNotExercised(got), "gap-fill strip not exercised in the upgrade boot (identity stage)")
}
