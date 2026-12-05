// file: core/kernel/cutover_blockers_legacy_test.go
// version: 1.0.0
// guid: 940460f7-b264-498b-980d-2699cfcb0d04
// last-edited: 2026-11-28

package kernel

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/datamigrate"
)

// errProbeUnbound is what the probe step's hooks return when Importers.Legacy
// hands them no reader: the shape books' M3 had, a nil Reader it then
// dereferenced.
var errProbeUnbound = errors.New("the step's legacy reader is not bound")

// legacyReadingBlockerStep is blockerFixtureStep declared through
// Manifest.Cutover, the way books declares M3, with FixBlocker and
// DeleteBlocker reading the row they edit through imp.Legacy, the way M3's
// hooks read theirs. reads counts the rows they read.
func legacyReadingBlockerStep(imp module.Importers, reads *int) datamigrate.DataMigration {
	m := blockerFixtureStep(false)
	read := func(ctx context.Context, key []byte) error {
		r := imp.Legacy("gcpd")
		if r == nil {
			return errProbeUnbound
		}
		v, err := r.Get(ctx, key)
		if err != nil {
			return err
		}
		if !strings.Contains(string(v), "Joker venom") && !strings.Contains(string(v), "Scarecrow toxin") {
			return errors.New("the step read a row that does not block: " + string(v))
		}
		*reads++
		return nil
	}
	fix, del := m.FixBlocker, m.DeleteBlocker
	m.FixBlocker = func(ctx context.Context, b *storage.Batch, key, value []byte) error {
		if err := read(ctx, key); err != nil {
			return err
		}
		return fix(ctx, b, key, value)
	}
	m.DeleteBlocker = func(ctx context.Context, b *storage.Batch, key []byte) ([]string, error) {
		if err := read(ctx, key); err != nil {
			return nil, err
		}
		return del(ctx, b, key)
	}
	return m
}

// TestCutoverBlockers_TheOpenBindsTheStepsLegacyReader: `storage cutover-blockers`
// opens with no Bind (core/app passes CutoverBlockersOptions{}), and a step's
// FixBlocker and DeleteBlocker still read the rows they edit through
// Importers.Legacy: the open binds it over its own store, as the boot and the
// dry run do. Without that bind the reader is nil, which books' M3 dereferenced
// on every real delete.
func TestCutoverBlockers_TheOpenBindsTheStepsLegacyReader(t *testing.T) {
	h, _ := dryRunHost(t, blockerRows())
	reads := 0
	c := testConfig(t, gcpdMod(storage.ClaimRetired).with(gcpdLevel1).with(func(m *module.Manifest) {
		m.Cutover = func(imp module.Importers) []datamigrate.DataMigration {
			return []datamigrate.DataMigration{legacyReadingBlockerStep(imp, &reads)}
		}
	}))
	c.StoragePath, c.StateDir = h.db, h.state

	cb, err := OpenCutoverBlockers(h.ctx, c, false, CutoverBlockersOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cb.Close() })
	blockers, err := cb.List(h.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := blockerKeys(blockers); !slices.Contains(got, "case:file/002") || !slices.Contains(got, "case:file/003") {
		t.Fatalf("List = %v, want case:file/002 and case:file/003 among the blockers", got)
	}
	if _, err := cb.Fix(h.ctx, []byte("case:file/002"), []byte("The Killing Joke, repaired"), "alfred"); err != nil {
		t.Fatalf("Fix with no Bind = %v", err)
	}
	res, err := cb.Delete(h.ctx, []byte("case:file/003"), "alfred")
	if err != nil {
		t.Fatalf("Delete with no Bind = %v", err)
	}
	if !slices.Equal(res.IDs, []string{"case-003"}) {
		t.Errorf("Delete IDs = %v, want [case-003]", res.IDs)
	}
	if reads != 2 {
		t.Errorf("the hooks read %d legacy rows through Importers.Legacy, want 2", reads)
	}
	if err := cb.Close(); err != nil {
		t.Fatal(err)
	}
	after := dumpDir(t, h.db)
	if after["case:file/002"] != "The Killing Joke, repaired" {
		t.Errorf("case:file/002 = %q after the fix", after["case:file/002"])
	}
	if _, ok := after["case:file/003"]; ok {
		t.Error("case:file/003 survived the delete")
	}
}
