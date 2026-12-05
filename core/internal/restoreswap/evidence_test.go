// file: core/internal/restoreswap/evidence_test.go
// version: 0.1.0
// guid: 0e6b9d52-4a17-4c83-b2f9-7d1e53a08c64
// last-edited: 2026-11-28

package restoreswap

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/cockroachdb/pebble/v2/vfs"

	"github.com/falkcorp/mediacore/storage/restorejournal"
)

// batEvidence is the facts an offline restore gathered: a flipped archive
// restored onto a host that had never served.
func batEvidence() *restorejournal.Evidence {
	seq, gen := uint64(0), uint64(4)
	return &restorejournal.Evidence{
		LocationFile: restorejournal.WitnessAbsent, OutgoingStore: restorejournal.WitnessAbsent, IncomingStore: restorejournal.WitnessSeen,
		OutgoingInstallID: "wayne-manor", IncomingInstallID: "arkham", ArchiveID: "joker-archive", DBPath: "/batcave/db/main.pebble",
		SourceJournalSeq: &seq, PlacedGeneration: &gen,
	}
}

func recordOf(t *testing.T, recs []restorejournal.Record, step string) restorejournal.Record {
	t.Helper()
	for _, r := range recs {
		if r.Step == step {
			return r
		}
	}
	t.Fatalf("no %s record in %v", step, steps(recs))
	return restorejournal.Record{}
}

// A restore boot of a build without the hook steps writes marker_written with
// HooksOwed, and that record carries the evidence the restore's intent did. An
// online stager gathers none: its record carries none, which the next boot
// reads as owed.
func TestRestoreAppliedCopiesTheIntentsEvidence(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		ev   *restorejournal.Evidence
	}{
		{"an offline restore's evidence", batEvidence()},
		{"an online stager's none", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := restoreSetup(t, restorejournal.KindArchive, "outside", false)
			f.in.Evidence = tc.ev
			if err := newSwapper(t, f.mem, testBuild, testNow).Stage(ctx, f.in); err != nil {
				t.Fatal(err)
			}
			if _, err := bootUntilReady(ctx, func() *Swapper { return newSwapper(t, f.mem, testBuild, testNow) }, bootSucceeds); err != nil {
				t.Fatal(err)
			}
			recs, err := ReadJournal(f.mem, stateDir, f.in.ID)
			if err != nil {
				t.Fatal(err)
			}
			mw := recordOf(t, recs, StepMarkerWritten)
			if !mw.HooksOwed {
				t.Fatalf("marker_written %+v: a build without the hook steps owes them", mw)
			}
			if !reflect.DeepEqual(mw.Evidence, tc.ev) {
				t.Errorf("marker_written evidence = %+v, want %+v", mw.Evidence, tc.ev)
			}
			if got := recordOf(t, recs, StepApplied); got.Evidence != nil {
				t.Errorf("applied carries evidence %+v: only the records that say the hooks are owed do", got.Evidence)
			}
		})
	}
}

// storage restore-offline hands its evidence to the swapper on the source, and
// the swapper records it on applied_offline, and puts it on the intent so a
// restore interrupted after the link finishes with it (the kernel's kill
// matrix cell). A source with none records none.
func TestRestoreOfflineRecordsTheSourcesEvidence(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		ev   *restorejournal.Evidence
	}{
		{"with evidence", batEvidence()},
		{"without", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mem := vfs.NewMem()
			if err := mem.MkdirAll(stateDir, 0o700); err != nil {
				t.Fatal(err)
			}
			db := dbPathOf("outside")
			makeStore(t, mem, db, 0, "live")
			s := newSwapper(t, mem, testBuild, testNow)
			const id = "20261128T000000Z-batcave"
			src := filepath.Join(restorejournal.StagingDir(db, id), "db")
			makeStore(t, mem, src, 1, "archive")
			if _, err := s.RestoreOffline(ctx, db, "alfred", OfflineSource{ID: id, Kind: restorejournal.KindArchive, Store: src,
				InstallID: "wayne-manor", ArchiveID: "joker-archive", Evidence: tc.ev}); err != nil {
				t.Fatal(err)
			}
			recs, err := ReadJournal(mem, stateDir, id)
			if err != nil {
				t.Fatal(err)
			}
			if got := recordOf(t, recs, StepAppliedOffline); !reflect.DeepEqual(got.Evidence, tc.ev) {
				t.Errorf("applied_offline evidence = %+v, want %+v", got.Evidence, tc.ev)
			}
		})
	}
}
