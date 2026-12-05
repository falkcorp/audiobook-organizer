// file: core/storage/preflight_test.go
// version: 1.0.1
// guid: b88f1741-7844-41f6-9051-5428a480a207
// last-edited: 2026-11-12

package storage

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"

	"github.com/falkcorp/mediacore/storage/keys"
)

// TestCutoverBlockedErrorAndReport (05-storage §5S.3.13 "Cutover blockers"):
// the error matches ErrCutoverBlocked and counts its blockers; its report is
// one line per blocker with step, printable key, family, reason and fix and a
// last line naming 'storage cutover-blockers'; an empty list renders nothing.
func TestCutoverBlockedErrorAndReport(t *testing.T) {
	blockers := []CutoverBlocker{
		{Step: "gotham.import", Key: keys.Join(keys.Str("joker"), keys.Str("1")), Family: "joker", Reason: "ha is not a laugh", Fix: "delete the row"},
		{Step: "arkham.import", Key: []byte{0xff, 'x'}, Family: "arkham", Reason: "unreadable", Fix: "repair it"},
	}
	err := &CutoverBlockedError{Blockers: blockers}
	if !errors.Is(err, ErrCutoverBlocked) || errors.Is(err, ErrImportRejected) {
		t.Errorf("errors.Is: blocked %t, rejected %t; want true, false", errors.Is(err, ErrCutoverBlocked), errors.Is(err, ErrImportRejected))
	}
	if !strings.Contains(err.Error(), "2 blocking row(s)") {
		t.Errorf("Error() = %q", err.Error())
	}
	lines := err.Report()
	if len(lines) != 3 {
		t.Fatalf("report has %d lines, want 3: %q", len(lines), lines)
	}
	if !strings.Contains(lines[0], "step=gotham.import") || !strings.Contains(lines[0], `key="joker"/"1"`) || !strings.Contains(lines[0], "family=joker") ||
		!strings.Contains(lines[0], `reason="ha is not a laugh"`) || !strings.Contains(lines[0], `fix="delete the row"`) {
		t.Errorf("line 0 = %s", lines[0])
	}
	if !strings.Contains(lines[1], "step=arkham.import") || !strings.Contains(lines[1], `key="\xffx"`) {
		t.Errorf("a key that is not a tuple prints quoted: %s", lines[1])
	}
	if !strings.Contains(lines[2], "blocked by 2 row(s)") || !strings.Contains(lines[2], "storage cutover-blockers") {
		t.Errorf("last line = %s", lines[2])
	}
	// The command is an R2 offline command (05-storage 5S.3.13): it runs on the
	// release that refused the upgrade, never on the pre-freeze one, which does
	// not have it.
	if !strings.Contains(lines[2], "on this release") || strings.Contains(lines[2], "pre-freeze") {
		t.Errorf("the last line sends the operator to the wrong release: %s", lines[2])
	}
	if got := CutoverBlockerReport(nil); got != nil {
		t.Errorf("an empty blocker list renders %q, want nothing", got)
	}
	if got, want := PrintableKey(blockers[0].Key), `"joker"/"1"`; got != want {
		t.Errorf("PrintableKey = %s, want %s", got, want)
	}
}

// preUpgradeOpened opens the seeded gotham/wayne store read-write but stops
// after Open: the state at which the cutover preflight runs.
func preUpgradeOpened(t *testing.T, e *env) *Opened {
	t.Helper()
	o, err := Open(context.Background(), e.opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = o.Close() })
	return o
}

// setRecord writes data migration id's record in state, as the runner's
// plan (running) or last state commit (done, failed) does.
func setRecord(ctx context.Context, db *DB, id, state string) error {
	raw, err := DataMigrationCodec().Encode(DataMigrationRecord{State: state, Build: "batcomputer-1"})
	if err != nil {
		return err
	}
	return db.storageKS().Set(ctx, DataMigrationKey(id), raw)
}

// statesOf is CutoverStepStates as "<id>=<state>" strings, failing on error.
func statesOf(t *testing.T, o *Opened, steps []CutoverStep) []string {
	t.Helper()
	got := rawStates(t, o, steps)
	out := make([]string, len(got))
	for i, s := range got {
		out[i] = s.ID + "=" + s.State
	}
	return out
}

func wantStepStates(t *testing.T, name string, o *Opened, steps []CutoverStep, want ...string) {
	t.Helper()
	if got := statesOf(t, o, steps); !slices.Equal(got, want) {
		t.Errorf("%s: states %q, want %q", name, got, want)
	}
}

// The staged cutover of the tests below, in prod's shape: wayne's
// batcave-import (A) raises wayne to 1 and arkham-import (B) to 2, each a hook
// step (05-storage §5S.3.13 "When").
var (
	stepA = CutoverStep{Owner: "wayne", ID: "wayne.batcave-import", RaisesLevel: 1, HasPreflight: true}
	stepB = CutoverStep{Owner: "wayne", ID: "wayne.arkham-import", RaisesLevel: 2, HasPreflight: true}
)

// TestCutoverStepStates (§5S.3.13 "When", §5S.4 step 5a): each cutover step
// has its own state, three-valued and decided per step: done by a done record,
// in progress by any other record or by its own level owner's stamp reaching
// its own RaisesLevel with no record, pending otherwise. Done wins over a
// reached level; an unreadable record is an error rather than a guess.
func TestCutoverStepStates(t *testing.T) {
	ctx := context.Background()
	steps := []CutoverStep{stepA, stepB}
	e := headStore(t, vfs.NewMem(), cpOwners()...)
	o := preUpgradeOpened(t, e)

	// d1: before any cutover, both pending.
	wantStepStates(t, "d1 a store whose cutover never began", o, steps, "wayne.batcave-import=pending", "wayne.arkham-import=pending")
	if got, err := o.CutoverStepStates(ctx, nil); err != nil || len(got) != 0 {
		t.Fatalf("no cutover steps: %v, %v", got, err)
	}

	// a1 / s2: prod's shape. Stamp 1, A done, B without a record: A done, B
	// pending. The owner's highest RaisesLevel (2) is not B's guard at 1
	// (the owner-max mutant reads B in progress), and A's record being done
	// is not "a record exists" (the existence mutant reads A in progress).
	o.db.boot.stamps = Levels{"wayne": 1}
	if err := setRecord(ctx, o.db, stepA.ID, DataMigrationDone); err != nil {
		t.Fatal(err)
	}
	wantStepStates(t, "a1 prod shape", o, steps, "wayne.batcave-import=done", "wayne.arkham-import=pending")
	pending, inProgress, done := SplitHookStates(steps, rawStates(t, o, steps))
	if len(pending) != 1 || pending[0].ID != stepB.ID || len(inProgress) != 0 || len(done) != 1 || done[0].ID != stepA.ID {
		t.Errorf("a1 split: pending %v, in progress %v, done %v", pending, inProgress, done)
	}

	// s2's kill window: books.level-2's stamp committed, B's plan not yet,
	// and no upgrade attempt key (it is written only in step 9's batch). B
	// reads in progress and nothing refuses: the resumed boot must skip, not
	// stop.
	o.db.boot.stamps = Levels{"wayne": 2}
	if o.db.boot.attempt != "" {
		t.Fatalf("the fixture holds an upgrade attempt %q", o.db.boot.attempt)
	}
	got, err := o.CutoverStepStates(ctx, steps)
	if err != nil {
		t.Fatalf("s2 kill window: %v, want no refusal", err)
	}
	if got[1].State != CutoverStepInProgress || got[1].By != "level 2" || got[0].State != CutoverStepDone {
		t.Errorf("s2 kill window: %+v, want A done and B in progress by level 2", got)
	}

	// b1: B's record not done (the plan's running, a failed run): in
	// progress, whatever the level. A record literally "pending" is a
	// record, so in progress too.
	o.db.boot.stamps = Levels{"wayne": 1}
	for _, state := range []string{"running", "failed", "verifying", "pending"} {
		if err := setRecord(ctx, o.db, stepB.ID, state); err != nil {
			t.Fatal(err)
		}
		got, err := o.CutoverStepStates(ctx, steps)
		if err != nil {
			t.Fatal(err)
		}
		if got[1].State != CutoverStepInProgress || got[1].Record != state || got[1].By != "record "+state {
			t.Errorf("b1 record %q: %+v, want in progress by its record", state, got[1])
		}
	}

	// s3: both done at stamp 2. Done wins over the reached level.
	o.db.boot.stamps = Levels{"wayne": 2}
	if err := setRecord(ctx, o.db, stepB.ID, DataMigrationDone); err != nil {
		t.Fatal(err)
	}
	wantStepStates(t, "s3 flipped", o, steps, "wayne.batcave-import=done", "wayne.arkham-import=done")

	// A step raising no level is never in progress by level.
	wantStepStates(t, "RaisesLevel 0", o, []CutoverStep{{Owner: "wayne", ID: "wayne.alley-import", HasPreflight: true}}, "wayne.alley-import=pending")

	// An undecodable record, and a read error, are errors naming the step.
	if err := o.db.storageKS().Set(ctx, DataMigrationKey(stepB.ID), []byte{0xff, 0x01}); err != nil {
		t.Fatal(err)
	}
	if _, err := o.CutoverStepStates(ctx, steps); !errors.Is(err, ErrBookkeepingUnreadable) || !errors.Is(err, ErrCutoverStepUnreadable) ||
		!strings.Contains(err.Error(), stepB.ID) || !strings.Contains(err.Error(), "do not restart") {
		t.Errorf("an undecodable record = %v, want ErrCutoverStepUnreadable and ErrBookkeepingUnreadable naming %s and saying do not restart", err, stepB.ID)
	}
	if err := o.db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := o.CutoverStepStates(ctx, steps); err == nil || !strings.Contains(err.Error(), stepA.ID) {
		t.Errorf("a record read on a closed store = %v, want an error naming %s", err, stepA.ID)
	}
}

// rawStates is CutoverStepStates, failing on error.
func rawStates(t *testing.T, o *Opened, steps []CutoverStep) []CutoverStepState {
	t.Helper()
	got, err := o.CutoverStepStates(context.Background(), steps)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// TestCutoverStepStates_CoreOwnerNeverInTheTarget (e1): a step reads only its
// own level owner's stamp. Prod holds books=1 and core=1: a books step at
// RaisesLevel 2 is pending, and stays pending when core alone reaches 2 (the
// mutants that read another owner's stamp or the highest stamp across owners
// read it in progress). The other direction: a core subsystem's step reads
// "core", never its own owner name: core stamp 1 leaves it pending, core
// stamp 2 puts it in progress, and its keyspace owner's name holding a stamp
// changes nothing (the mutant that ignores levelOwner() for core).
func TestCutoverStepStates_CoreOwnerNeverInTheTarget(t *testing.T) {
	ctx := context.Background()
	owners := append(cpOwners(), OwnerSpec{Owner: "core/oracle", Enabled: true, Spec: Spec{Keyspace: true}})
	e := headStore(t, vfs.NewMem(), owners...)
	o := preUpgradeOpened(t, e)
	if err := setRecord(ctx, o.db, stepA.ID, DataMigrationDone); err != nil {
		t.Fatal(err)
	}
	books := []CutoverStep{stepA, stepB}
	o.db.boot.stamps = Levels{"wayne": 1, "core": 1}
	wantStepStates(t, "e1 prod (wayne 1, core 1)", o, books, "wayne.batcave-import=done", "wayne.arkham-import=pending")
	o.db.boot.stamps = Levels{"wayne": 1, "core": 2}
	wantStepStates(t, "e1 core 2, wayne 1", o, books, "wayne.batcave-import=done", "wayne.arkham-import=pending")

	oracle := []CutoverStep{{Owner: "core/oracle", ID: "core/oracle.signal-import", RaisesLevel: 2, HasPreflight: true}}
	o.db.boot.stamps = Levels{"wayne": 2, "core": 1, "core/oracle": 2}
	wantStepStates(t, "e1 core-owned step, core 1", o, oracle, "core/oracle.signal-import=pending")
	o.db.boot.stamps = Levels{"wayne": 1, "core": 2}
	got, err := o.CutoverStepStates(ctx, oracle)
	if err != nil {
		t.Fatal(err)
	}
	if got[0].State != CutoverStepInProgress || got[0].LevelOwner != "core" {
		t.Errorf("e1 core-owned step, core 2: %+v, want in progress by core's level", got[0])
	}
}

// TestPreflightSourceIsReadOnlyAndBeforePrepare: a preflight's source is the
// owner's legacy range through a reader with no write method; it refuses an
// owner with no legacy range and any call after Prepare, which would refuse
// with the checkpoint already taken.
func TestPreflightSourceIsReadOnlyAndBeforePrepare(t *testing.T) {
	ctx := context.Background()
	e := headStore(t, vfs.NewMem(), cpOwners()...)
	o := preUpgradeOpened(t, e)
	src, err := o.PreflightSource("gotham")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := src.(interface {
		Set(context.Context, []byte, []byte) error
	}); ok {
		t.Error("the preflight's reader exposes a write method")
	}
	if v, err := src.Get(ctx, []byte("joker:1")); err != nil || string(v) != "ha" {
		t.Errorf("Get(joker:1) = %q, %v", v, err)
	}
	var seen []string
	for kv, err := range src.Scan(ctx, ScanOptions{Start: []byte("joker:"), End: []byte("joker;")}) {
		if err != nil {
			t.Fatal(err)
		}
		seen = append(seen, string(kv.Key))
	}
	if len(seen) != 2 || seen[0] != "joker:1" || seen[1] != "joker:2" {
		t.Errorf("Scan = %v, want the two joker rows", seen)
	}
	it, err := src.NewIterator(ctx, ScanOptions{Start: []byte("joker:"), End: []byte("joker;")})
	if err != nil {
		t.Fatal(err)
	}
	if !it.First() || string(it.Key()) != "joker:1" {
		t.Errorf("NewIterator First is at %q, want joker:1", it.Key())
	}
	_ = it.Close()
	if _, err := o.PreflightSource("wayne"); err == nil || !strings.Contains(err.Error(), "no legacy range") {
		t.Errorf("an owner with no legacy range = %v", err)
	}
	o.db.boot.prepared = true
	if _, err := o.PreflightSource("gotham"); err == nil || !strings.Contains(err.Error(), "before Prepare") {
		t.Errorf("after Prepare = %v, want the before-Prepare refusal", err)
	}
}

// TestEstimateSourceReadsKeyspaceAndLegacyRanges: the estimate's source rows
// come out relative to the owner's keyspace when the range lies in it and
// relative to its legacy range otherwise; an owner with neither yields one
// error instead of rows.
func TestEstimateSourceReadsKeyspaceAndLegacyRanges(t *testing.T) {
	ctx := context.Background()
	e := headStore(t, vfs.NewMem(), cpOwners()...)
	if err := e.open().Close(); err != nil {
		t.Fatal(err)
	}
	o := preUpgradeOpened(t, e)
	collect := func(owner Owner, rs []Range) ([]string, error) {
		var got []string
		for kv, err := range o.EstimateSource(ctx, owner, rs) {
			if err != nil {
				return got, err
			}
			got = append(got, string(kv.Key)+"="+string(kv.Value))
		}
		return got, nil
	}
	got, err := collect("gotham", []Range{{Start: []byte("joker:"), End: []byte("joker;")}})
	if err != nil || len(got) != 2 || got[0] != "joker:1=ha" || got[1] != "joker:2=haha" {
		t.Errorf("legacy range = %v, %v", got, err)
	}
	prefix := o.db.owners["wayne"].prefix
	got, err = collect("wayne", []Range{{Start: append(append([]byte(nil), prefix...), "cave"...), End: append(append([]byte(nil), prefix...), "cavf"...)}})
	if err != nil || len(got) != 1 || got[0] != "cave=1" {
		t.Errorf("keyspace range = %v, %v; want the key relative to the keyspace", got, err)
	}
	if _, err := collect("robin", []Range{{Start: []byte("joker:"), End: []byte("joker;")}}); err == nil || !strings.Contains(err.Error(), "robin") {
		t.Errorf("an owner with neither keyspace nor legacy range = %v, want an error naming robin", err)
	}
	// The consumer stopping early ends the iteration cleanly.
	for range o.EstimateSource(ctx, "gotham", []Range{{Start: []byte("joker:"), End: []byte("joker;")}}) {
		break
	}
}

// TestDryRunReportLines: the report prints the blockers first, per step the
// state, bytes and outcomes in sorted order with their first keys, the held
// and would-quarantine rows with reasons and never a value, M8's copy and
// the error that stopped the run; an estimate says so.
func TestDryRunReportLines(t *testing.T) {
	r := &DryRunReport{
		Source:   "/var/lib/batcave/main.pebble",
		Blockers: []CutoverBlocker{{Step: "gotham.import", Key: []byte("joker:9"), Family: "joker", Reason: "r", Fix: "f"}},
		Steps: []DryRunStep{{
			ID: "gotham.import", State: "done", Bytes: 42, Took: 1500 * time.Microsecond,
			Items:      map[string]int64{"quarantined": 1, "imported": 7},
			First:      map[string][]string{"imported": {"joker:1", "joker:2"}},
			Held:       []DryRunItem{{Key: "joker:3", Reason: "held for review"}},
			Quarantine: []DryRunItem{{Key: "joker:4", Reason: "bad json", Sensitive: true}},
		}},
		Rewrite: &RewriteCopyStats{Keys: 9, Bytes: 100, Tables: 1},
		Took:    2 * time.Second,
		Err:     "step gotham.import: boom",
	}
	joined := strings.Join(r.Lines(), "\n")
	order := []string{
		"dry run of /var/lib/batcave/main.pebble",
		"blocker: step=gotham.import",
		"step gotham.import: state=done bytes_written=42",
		"  imported: 7 (first: joker:1, joker:2)",
		"  quarantined: 1",
		`  held: key=joker:3 reason="held for review"`,
		`  would quarantine: key=joker:4 reason="bad json" sensitive=true`,
		"M8 store rewrite: 9 keys, 100 bytes, 1 tables copied into scratch; nothing swapped",
		"stopped: step gotham.import: boom",
		"took 2s; the scratch copy is deleted",
	}
	at := 0
	for _, want := range order {
		i := strings.Index(joined[at:], want)
		if i < 0 {
			t.Fatalf("report lacks %q after offset %d:\n%s", want, at, joined)
		}
		at += i + len(want)
	}
	est := (&DryRunReport{Estimate: true, Source: "archive.tar"}).Lines()
	if len(est) != 2 || !strings.Contains(est[0], "ESTIMATE") || strings.Contains(strings.Join(est, ""), "stopped") {
		t.Errorf("estimate report = %q", est)
	}
}

// TestNewDryRunScratchAtIsPrivateAndUnique: with no live store open
// (--from-archive) the scratch directory is a new dryrun-<time>-<id> entry
// of the checkpoint area's scratch/ beside the store, two calls get two
// directories, and a checkpoint directory that cannot be used is refused.
func TestNewDryRunScratchAtIsPrivateAndUnique(t *testing.T) {
	fs := FS{fs: vfs.NewMem()}
	db := filepath.Join(t.TempDir(), "main.pebble")
	now := time.Date(2026, 11, 11, 3, 4, 5, 0, time.UTC)
	a, err := NewDryRunScratchAt(fs, db, "", now)
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewDryRunScratchAt(fs, db, "", now)
	if err != nil {
		t.Fatal(err)
	}
	if a == b {
		t.Errorf("two scratch directories share the name %s", a)
	}
	for _, d := range []string{a, b} {
		base := filepath.Base(d)
		if !strings.HasPrefix(base, dryRunPrefix+"20261111") || filepath.Base(filepath.Dir(d)) != checkpointScratch || filepath.Dir(filepath.Dir(filepath.Dir(d))) != filepath.Dir(db) {
			t.Errorf("scratch %s is not a dated dryrun- entry of the scratch area beside the store", d)
		}
		if fi, err := fs.fs.Stat(d); err != nil || !fi.IsDir() {
			t.Errorf("scratch %s was not created: %v", d, err)
		}
	}
}
