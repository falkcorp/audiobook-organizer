// file: core/storage/legacy_test.go
// guid: 8e3b1d74-5a9c-4f20-b6e8-2d7c0a4f9e15

package storage

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// TestLegacyClaimsNeverRefuseBlindWrites (05-storage §5S.10, A-3): a blind
// Set, Delete and DeleteRange in a Serialized legacy claim commit and leave
// no record (no claim-violation series); a Serialized legacy write takes its
// key's stripe, and a DeleteRange there takes every stripe; an Expect on a
// key of a non-Serialized claim fails with ErrNotSerialized, and on a
// Serialized one is admitted.
func TestLegacyClaimsNeverRefuseBlindWrites(t *testing.T) {
	ctx := context.Background()
	db := newEnv(t, serializedOwners()...).open()
	lr, ok := db.Legacy("gotham")
	if !ok {
		t.Fatal("gotham has no legacy range")
	}
	var took []int
	db.hooks.stripes = func(n int) { took = append(took, n) }

	if err := lr.Set(ctx, []byte("joker_counter"), []byte("7")); err != nil {
		t.Fatalf("blind Set in a Serialized legacy claim: %v", err)
	}
	if err := lr.Delete(ctx, []byte("joker_counter")); err != nil {
		t.Fatalf("blind Delete in a Serialized legacy claim: %v", err)
	}
	if err := lr.DeleteRange(ctx, []byte("joker_counter"), []byte("joker_counter\x00")); err != nil {
		t.Fatalf("blind DeleteRange in a Serialized legacy claim: %v", err)
	}
	if want := []int{1, 1, stripeCount}; len(took) != len(want) || took[0] != want[0] || took[1] != want[1] || took[2] != want[2] {
		t.Fatalf("stripes taken = %v, want %v (one per Serialized write, every stripe for the DeleteRange)", took, want)
	}
	if v := db.ClaimViolations(); len(v) != 0 {
		t.Fatalf("blind legacy writes left violation records %v", v)
	}

	mustErrIs(t, lr.NewBatch().Expect(lr, []byte("joker:1"), nil), ErrNotSerialized)
	b := lr.NewBatch()
	if err := b.Expect(lr, []byte("joker_counter"), nil); err != nil {
		t.Fatalf("Expect in a Serialized legacy claim: %v", err)
	}
	if err := b.Set([]byte("joker_counter"), []byte("8")); err != nil {
		t.Fatal(err)
	}
	if err := b.Commit(ctx, Sync); err != nil {
		t.Fatalf("an Expect-checked legacy write: %v", err)
	}
	got, err := lr.Get(ctx, []byte("joker_counter"))
	if err != nil || string(got) != "8" {
		t.Fatalf("joker_counter = %q, %v; want 8", got, err)
	}
}

// TestOrphanedClaimNeedsTakeover (05-storage §5S.10, §5S.3.4 rule 5, DATA-28):
// a removed module's claims stay on the claim ledger, and no other owner
// re-owns them in silence. A build that drops the owner boots and no handle
// reaches its rows; a build whose claim overlaps the orphan without naming
// the former owner in TakesOver is refused at boot; with TakesOver it boots
// and reads the rows the former owner left.
func TestOrphanedClaimNeedsTakeover(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, OwnerSpec{Owner: "gotham", Enabled: true, Spec: Spec{Claims: gothamClaims()}})
	db := e.open()
	lr, _ := db.Legacy("gotham")
	if err := lr.Set(ctx, []byte("joker:1"), []byte("ha")); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	riddler := func(c Claim) []OwnerSpec {
		return []OwnerSpec{{Owner: "riddler", Enabled: true, Spec: Spec{Claims: []Claim{c}}}}
	}

	// Removed, nothing claims its range: the boot succeeds and the orphan's
	// rows are reachable by no handle.
	e.opts.Owners = riddler(Claim{Prefix: "enigma:", Mode: ClaimReadWrite})
	db = e.open()
	other, _ := db.Legacy("riddler")
	if _, err := other.Get(ctx, []byte("joker:1")); err == nil {
		t.Fatal("another owner read the removed owner's row")
	}
	mustErrIs(t, other.Set(ctx, []byte("joker:2"), []byte("x")), ErrOutsideKeyspace)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// Claimed without TakesOver: refused, naming the former owner.
	e.opts.Owners = riddler(Claim{Prefix: "joker:", Mode: ClaimReadWrite})
	_, err := e.tryOpen()
	mustErrIs(t, err, ErrClaimConflict)
	if !strings.Contains(err.Error(), "orphaned claim") || !strings.Contains(err.Error(), `TakesOver: "gotham"`) {
		t.Fatalf("the refusal does not name the orphan and its takeover: %v", err)
	}

	// Taken over explicitly: boots and reads the former owner's row.
	e.opts.Owners = riddler(Claim{Prefix: "joker:", Mode: ClaimReadWrite, TakesOver: "gotham"})
	db = e.open()
	took, _ := db.Legacy("riddler")
	got, err := took.Get(ctx, []byte("joker:1"))
	if err != nil || string(got) != "ha" {
		t.Fatalf("joker:1 after the takeover = %q, %v; want ha", got, err)
	}
}

// TestStepsAboveTheFloor (05-storage §5S.3.5, R2-4, DATA7-7): an owner whose
// UpgradeFloor lets it delete its steps through the floor's Version registers
// its steps from Version+1. A fresh install records every version through the
// floor applied, an upgraded store at the floor runs only the steps above it,
// and a step list that neither starts at 1 nor just above the floor is
// refused at registration.
func TestStepsAboveTheFloor(t *testing.T) {
	var ran []int
	step := func(v int) Migration {
		return Migration{Version: v, Name: fmt.Sprintf("s%d", v), Compat: Additive, Up: func(context.Context, *MigrationTx) error {
			ran = append(ran, v)
			return nil
		}}
	}
	floor := &UpgradeFloor{Owner: "gotham", Version: 3, InstallFirst: "v-floor"}
	floored := func(steps ...Migration) []OwnerSpec {
		return []OwnerSpec{{Owner: "gotham", Enabled: true, Spec: Spec{Claims: gothamVSClaims(), VersionSource: &fakeVersionSource{},
			UpgradeFloor: floor, Migrations: steps}}}
	}

	t.Run("fresh", func(t *testing.T) {
		ran = nil
		e := newEnv(t, floored(step(4))...)
		db := e.open()
		if got := db.AppliedVersion("gotham"); got != 4 || len(ran) != 0 {
			t.Fatalf("fresh install: version %d, ran %v; want 4 recorded applied, nothing run", got, ran)
		}
		recs := db.boot.applied["gotham"]
		for v := 1; v <= 3; v++ {
			if recs[v].Name != FloorStepName {
				t.Fatalf("version %d recorded as %q, want %q", v, recs[v].Name, FloorStepName)
			}
		}
	})
	t.Run("upgrade", func(t *testing.T) {
		e := newEnv(t, []OwnerSpec{{Owner: "gotham", Enabled: true, Spec: Spec{Claims: gothamVSClaims(), VersionSource: &fakeVersionSource{},
			Migrations: []Migration{step(1), step(2), step(3)}}}}...)
		upgrade(t, e, floored(step(4), step(5))...)
		ran = nil
		db := e.open()
		if got := db.AppliedVersion("gotham"); got != 5 || !slices.Equal(ran, []int{4, 5}) {
			t.Fatalf("upgrade: version %d, ran %v; want 5 after running 4 and 5", got, ran)
		}
	})
	for name, first := range map[string]int{"below": 2, "gap": 5} {
		t.Run("starts-"+name, func(t *testing.T) {
			e := newEnv(t, floored(step(first))...)
			if _, err := e.tryOpen(); err == nil || !strings.Contains(err.Error(), "contiguous") {
				t.Fatalf("steps from %d under a floor at 3: err = %v, want the contiguity refusal", first, err)
			}
		})
	}
}
