// file: internal/books/production_shaped_r2_test.go
// version: 0.1.0
// guid: 7c2a95e1-4b38-4d60-a1f7-0e9b3d58c624
// last-edited: 2026-11-28

package books

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The R2-shaped store's boot-time measurement: TestProductionShapedStore_BootTime
// for the store scripts/r2corpus/shapedr2 grows from the frozen R2 fixture
// (testdata/r2store), which is the store the R3 upgrade floor boots. The R0 test
// (production_shaped_test.go) boots an R0-derived store through the flip, and
// stays R2's scale gate until R3-02e-1 lands; this one is the scale gate that
// survives it. Its helpers are shaped_r2_support_test.go's, so the R0 test's
// file can go without it.
//
// It measures two boots. The first boot of the grown store by the current build
// is the upgrade boot, and the generator's identity stage is that boot (it must
// boot to mint keys through core): every pending migration, books' and core's
// own, runs inside it, and the stage records its phase samples and time in
// generator_report.json. This test reads them from there and holds them to the
// limit, then boots a copy of the store once more (the second boot) to ready.
//
// Environment, deliberately not the R0 test's names so a run of the whole package
// with one store set never boots the other test on it:
//
//	R2STORE_SHAPED_STORE          the generated store; unset skips the test
//	R2STORE_SHAPED_OUT            directory boot_time.json is written to
//
// The limit both boots are held to is not an environment setting: it is a
// default deploy's ready wait, the Makefile's DEPLOY_READY_TIMEOUT default,
// read from the Makefile (shapedR2DeployReadyWait) so the two cannot drift. A
// production-shaped upgrade boot slower than that needs the cutover's deploy to
// raise DEPLOY_READY_TIMEOUT, which is what the red says.
const (
	shapedR2BootTimeFile = "boot_time.json"
	shapedR2StoreEnv     = "R2STORE_SHAPED_STORE"
	shapedR2OutEnv       = "R2STORE_SHAPED_OUT"
)

// shapedR2DeployReadyDefault finds the Makefile's DEPLOY_READY_TIMEOUT default.
var shapedR2DeployReadyDefault = regexp.MustCompile(`(?m)^DEPLOY_READY_TIMEOUT \?= ([0-9]+)[ \t]*$`)

// shapedR2DeployReadyWait is the gate's limit: the seconds a default deploy
// waits for ready (the Makefile's DEPLOY_READY_TIMEOUT default, which
// scripts/deploy-wait-ready.sh is handed), read from the repository's Makefile.
func shapedR2DeployReadyWait(t *testing.T) time.Duration {
	t.Helper()
	wd, err := os.Getwd()
	require.NoError(t, err)
	raw, err := os.ReadFile(filepath.Join(wd, "..", "..", "Makefile"))
	require.NoError(t, err)
	m := shapedR2DeployReadyDefault.FindSubmatch(raw)
	require.NotNil(t, m, "the Makefile sets no `DEPLOY_READY_TIMEOUT ?= <seconds>` default: the R2-shaped gate's limit is read from it")
	n, err := strconv.Atoi(string(m[1]))
	require.NoError(t, err)
	require.Positive(t, n, "DEPLOY_READY_TIMEOUT")
	return time.Duration(n) * time.Second
}

// TestShapedR2DeployReadyWait pins that the gate's limit can be read: a
// Makefile whose default moved to another form would otherwise fail only the
// scale-1 job.
func TestShapedR2DeployReadyWait(t *testing.T) {
	assert.Positive(t, shapedR2DeployReadyWait(t))
}

// shapedR2OverLimit is the red in deploy terms.
func shapedR2OverLimit(boot string, seconds float64, wait time.Duration) string {
	return fmt.Sprintf("a production-shaped %s took %.1f s, longer than a default deploy's ready wait of %.0f s: raise DEPLOY_READY_TIMEOUT for the cutover or shorten the boot",
		boot, seconds, wait.Seconds())
}

// bootShapedR2Store boots the composition on the store copy at work as serve
// runs a store R2 left (shapedBootConfig) and returns the boot's phase samples
// and the seconds from the start of the boot to "ready":true on /health.
func bootShapedR2Store(t *testing.T, work string, wait time.Duration) ([]shapedR2Phase, float64) {
	t.Helper()
	edit, opt := shapedBootConfig(t, work)
	start := time.Now()
	r := runComposedIn(t, filepath.Join(work, "state"), edit, nil, opt, nil)
	for deadline := start.Add(wait); ; time.Sleep(50 * time.Millisecond) {
		ready, err := shapedReady(r.composed)
		require.NoError(t, err)
		if ready {
			break
		}
		require.Truef(t, time.Now().Before(deadline), "%s (/health never reported ready)", shapedR2OverLimit("second boot", time.Since(start).Seconds(), wait))
	}
	seconds := time.Since(start).Seconds()
	phases := shapedR2BootPhases(t, r.app)
	// The stop is timed and logged before it is asserted on: a store this size can
	// spend the kernel's shutdown budget in storage close, and the number says where.
	stopped := time.Now()
	err := r.stop()
	t.Logf("boot ready in %.1fs, stop took %.1fs (err: %v)", seconds, time.Since(stopped).Seconds(), err)
	require.NoError(t, err)
	return phases, seconds
}

// TestProductionShapedStoreR2_BootTime checks that
// $R2STORE_SHAPED_OUT/generator_report.json describes the plan at scale 1, holds
// the upgrade boot it records (the identity stage's) to the limit, boots the
// current build on a copy of the R2-shaped store (R2STORE_SHAPED_STORE) after
// checking the copy against store_manifest.json, so the boot never runs on a
// partial or smaller store, and writes $R2STORE_SHAPED_OUT/boot_time.json: both
// boots by name, their phase samples and times, and the limit.
func TestProductionShapedStoreR2_BootTime(t *testing.T) {
	src := os.Getenv(shapedR2StoreEnv)
	if src == "" {
		t.Skipf("%s is not set: no R2-shaped store to boot (CI generates one; see scripts/r2corpus/gen_r2_shaped_store.py)", shapedR2StoreEnv)
	}
	out := os.Getenv(shapedR2OutEnv)
	require.NotEmpty(t, out, "%s: where boot_time.json goes", shapedR2OutEnv)
	require.NoError(t, os.MkdirAll(out, 0o755))
	wait := shapedR2DeployReadyWait(t)

	// The store must be the plan at full scale before its boot means anything: a
	// store generated at the cell's scale, or one short of its plan, boots faster.
	rep := shapedR2RequireReport(t, filepath.Join(out, shapedR2ReportFile), 1)

	// The gate's threshold applies to the upgrade boot: that is where the R3
	// upgrade's migrations run. The stage could only have recorded it by running.
	upgrade := rep.Identity.UpgradeBoot
	require.NotNil(t, upgrade, "%s records no upgrade boot: the identity stage predates it, or did not run", shapedR2ReportFile)
	assert.Equal(t, shapedR2UpgradeBootName, upgrade.Name)
	assert.True(t, slices.ContainsFunc(upgrade.Phases, func(p shapedR2Phase) bool { return p.Phase == "P4b" }),
		"the upgrade boot has no P4b sample on kernel_boot_phase_seconds: %v", upgrade.Phases)
	for _, p := range upgrade.Phases {
		assert.GreaterOrEqual(t, p.Seconds, 0.0, "upgrade boot %s/%s", p.Phase, p.Step)
	}
	assert.Greater(t, upgrade.Seconds, 0.0)
	assert.LessOrEqualf(t, upgrade.Seconds, wait.Seconds(), "%s", shapedR2OverLimit("upgrade boot", upgrade.Seconds, wait))
	// What the upgrade boot did not do on this store is said in so many words,
	// in the log and in boot_time.json, never only implied by a fast number.
	require.NotNil(t, upgrade.GapFillStrip, "the upgrade boot records nothing about the gap-fill strip: the identity stage predates the record")
	var notExercised []string
	if !upgrade.GapFillStrip.Exercised {
		notExercised = append(notExercised, shapedR2StripNotExercised(upgrade.GapFillStrip))
	}
	for _, n := range notExercised {
		t.Log(n)
	}

	var entries []shapedR2ManifestEntry
	raw, err := os.ReadFile(filepath.Join(src, shapedR2StoreManifest))
	require.NoError(t, err, "the generator writes %s beside the store", shapedR2StoreManifest)
	require.NoError(t, json.Unmarshal(raw, &entries))
	require.NotEmpty(t, entries, shapedR2StoreManifest)

	work := t.TempDir()
	shapedR2CopyStore(t, src, work)
	shapedR2VerifyStore(t, work, entries)
	if t.Failed() {
		t.Fatal("the copy does not match store_manifest.json: not booting on a partial store")
	}

	// root_dir has no environment name: R2 leaves it in the settings blob, which
	// names the generator's build directory. The copy's blob is pointed at the
	// copy offline, once, before the first boot opens the store (the Engine
	// projects the blob before any composed-boot hook runs).
	shapedRepointRoot(t, work)
	// bootShapedR2Store fails the test past the limit, so the second boot is held
	// to it as well.
	phases, ready := bootShapedR2Store(t, work, wait)
	for _, p := range phases {
		assert.GreaterOrEqual(t, p.Seconds, 0.0, "second boot %s/%s", p.Phase, p.Step)
	}
	assert.Greater(t, ready, 0.0)
	doc, err := json.MarshalIndent(shapedR2BootTime{
		UpgradeBoot:  *upgrade,
		SecondBoot:   shapedR2Boot{Name: shapedR2SecondBootName, MeasuredTo: shapedR2SecondMeasuredTo, Seconds: ready, Phases: phases},
		LimitSeconds: wait.Seconds(),
		NotExercised: notExercised,
	}, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(out, shapedR2BootTimeFile), append(doc, '\n'), 0o644))
	t.Logf("%s built in %.1fs (%d phase samples), %s ready in %.1fs, limit %s",
		shapedR2UpgradeBootName, upgrade.Seconds, len(upgrade.Phases), shapedR2SecondBootName, ready, wait)
}
