// file: internal/books/production_shaped_r2_test.go
// version: 0.1.0
// guid: 7c2a95e1-4b38-4d60-a1f7-0e9b3d58c624
// last-edited: 2026-11-28

package books

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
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
// survives it. It writes the same boot_time.json format. Its helpers are
// shaped_r2_support_test.go's, so the R0 test's file can go without it.
//
// Environment, deliberately not the R0 test's names so a run of the whole package
// with one store set never boots the other test on it:
//
//	R2STORE_SHAPED_STORE          the generated store; unset skips the test
//	R2STORE_SHAPED_OUT            directory boot_time.json is written to
//	R2STORE_SHAPED_READY_TIMEOUT  longest wait for ready on /health (default 25m)
const (
	shapedR2DefaultWait  = 25 * time.Minute
	shapedR2BootTimeFile = "boot_time.json"
	shapedR2StoreEnv     = "R2STORE_SHAPED_STORE"
	shapedR2OutEnv       = "R2STORE_SHAPED_OUT"
	shapedR2TimeoutEnv   = "R2STORE_SHAPED_READY_TIMEOUT"
)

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
		require.Truef(t, time.Now().Before(deadline), "/health never reported ready within %s", wait)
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

// TestProductionShapedStoreR2_BootTime boots the current build twice on a copy
// of the R2-shaped store (R2STORE_SHAPED_STORE), after checking that
// $R2STORE_SHAPED_OUT/generator_report.json describes the plan at scale 1 and the
// copy against store_manifest.json, so the boot never runs on a partial or
// smaller store, and writes
// $R2STORE_SHAPED_OUT/boot_time.json: the first boot's phase samples and ready
// time, and a second boot's (the steady one).
func TestProductionShapedStoreR2_BootTime(t *testing.T) {
	src := os.Getenv(shapedR2StoreEnv)
	if src == "" {
		t.Skipf("%s is not set: no R2-shaped store to boot (CI generates one; see scripts/r2corpus/gen_r2_shaped_store.py)", shapedR2StoreEnv)
	}
	out := os.Getenv(shapedR2OutEnv)
	require.NotEmpty(t, out, "%s: where boot_time.json goes", shapedR2OutEnv)
	require.NoError(t, os.MkdirAll(out, 0o755))
	wait := shapedR2DefaultWait
	if v := os.Getenv(shapedR2TimeoutEnv); v != "" {
		d, err := time.ParseDuration(v)
		require.NoError(t, err, shapedR2TimeoutEnv)
		wait = d
	}

	// The store must be the plan at full scale before its boot means anything: a
	// store generated at the cell's scale, or one short of its plan, boots faster.
	shapedR2RequireReport(t, filepath.Join(out, shapedR2ReportFile), 1)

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
	phases, ready := bootShapedR2Store(t, work, wait)
	_, steady := bootShapedR2Store(t, work, wait)

	assert.True(t, slices.ContainsFunc(phases, func(p shapedR2Phase) bool { return p.Phase == "P4b" }),
		"no P4b sample on kernel_boot_phase_seconds: %v", phases)
	for _, p := range phases {
		assert.GreaterOrEqual(t, p.Seconds, 0.0, "%s/%s", p.Phase, p.Step)
	}
	assert.Greater(t, ready, 0.0)
	assert.Greater(t, steady, 0.0)
	doc, err := json.MarshalIndent(shapedR2BootTime{Phases: phases, ReadySeconds: ready, SteadyReadySeconds: steady}, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(out, shapedR2BootTimeFile), append(doc, '\n'), 0o644))
	t.Logf("first boot ready in %.1fs, steady boot %.1fs, %d phase samples", ready, steady, len(phases))
}
