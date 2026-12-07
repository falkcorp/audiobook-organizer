// file: internal/maintenance/jobs/policy_declaration_test.go
// version: 1.11.1
// guid: 6d2f8b41-9e73-4c05-a8d6-1b47e903fa25
// last-edited: 2026-12-07

package jobs_test

import (
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/maintenance"
	_ "github.com/falkcorp/audiobook-organizer/internal/maintenance/jobs"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

// wantJobCount is the number of registered maintenance jobs. Verified five ways on
// 2026-08-17: 37 `maintenance.Register` calls under internal/maintenance/jobs, 37
// files containing one, 37 Run receivers, 37 non-test job files — and, most
// conclusively, exactly 37 compiler errors when Policy() was first added to the
// MaintenanceJob interface.
//
// A four-way agreement is not what makes this trustworthy; a naming-shaped survey
// of the same population returned 35 and was wrong. The compiler is the instrument
// that cannot miss one, because a job that fails to implement the interface cannot
// build.
//
// 2026-09-10: 38 → 37. `fix-library-states` was deleted (not merely unregistered)
// because it wrote a present/missing `library_state` vocabulary nothing consumes
// and would have emptied the ABS-visible library — see
// fix_library_states_test.go, which pins its absence. Re-counted after the
// removal: `maintenance.All()` returns 37 and there are 37 `maintenance.Register`
// calls across 37 non-test files under internal/maintenance/jobs.
//
// 2026-09-20: 37 → 38. `repoint-version-primary` was added
// (repoint_version_primary.go): it moves is_primary_version from an organized
// single-chapter book onto its imported twin so a chapter run whose members are
// all non-primary versions can be consolidated.
//
// 2026-10-07: 38 → 37. `generate-itl-tests` was deleted with iTunes write-back
// (iTunes is import-only): it wrote synthetic .itl variants for testing the
// removed writers.
//
// 2026-10-13: 37 → 36. `cleanup-backups` was deleted (04-P3b): it removed every
// *.backup / *.bak file with no age test, and the nightly
// maintenance.cleanup-old-backups is the one backup sweep. Its op ID is in
// opscatalog.Tombstones.
//
// 2026-10-14: 36 → 35. `fix-book-file-paths` was deleted (04-P14d): it only
// set Missing=true, and maintenance.mark-missing-files sets and clears it. Its
// op ID is in opscatalog.Tombstones.
//
// 2026-10-14: 35 → 34. `repair-missing-files` was deleted (04-P14e): the
// maintenance.missing-file-repoint and maintenance.recover-missing-files ops
// replace it. Its op ID is in opscatalog.Tombstones. It was one of the
// CanResume()==true jobs, so the resumable count drops from 9 to 8.
//
// 2026-10-15: 34 → 33. `bulk-fetch-metadata` was deleted (04-P14f):
// library.bulk-metadata-fetch (apply) and metadata.candidate-fetch (candidate
// cache) replace it. Its op ID is in opscatalog.Tombstones. It was one of
// the CanResume()==true jobs, so the resumable count drops from 8 to 7.
//
// 2026-10-18: 33 → 34. `backfill-merge-undo-pointers` was added: it gives
// older combine and sibling-move journals the undo pointer POST
// /operations/:id/revert follows. CanResume()==false, so the resumable count
// stays 7.
const wantJobCount = 34

// TestEveryJobDeclaresAUsablePolicy is the reason ExecutionPolicy can be a struct
// rather than five separate interface methods.
//
// The compile break from adding Policy() guarantees every job AUTHOR was forced to
// answer, but not that the ANSWER is usable: `return maintenance.ExecutionPolicy{}`
// compiles cleanly and yields ResumeUnspecified and LivenessUnspecified, both of
// which are `= iota` = 0. RegisterOp rejects each (registry.go:433-434) — but only
// at server startup, which in PR-2 means a failed deploy rather than a failed build.
//
// This test moves that failure to `go test`. Do not delete it without first
// converting ExecutionPolicy's fields into separate interface methods.
func TestEveryJobDeclaresAUsablePolicy(t *testing.T) {
	jobs := maintenance.All()
	if len(jobs) == 0 {
		t.Fatal("no maintenance jobs registered; this test would pass vacuously")
	}
	if len(jobs) != wantJobCount {
		t.Errorf("registered job count = %d, want %d — if a job was added or removed "+
			"deliberately, update wantJobCount; if not, one was silently dropped",
			len(jobs), wantJobCount)
	}

	for _, job := range jobs {
		t.Run(job.ID(), func(t *testing.T) {
			p := job.Policy()

			if p.ResumePolicy == opsregistry.ResumeUnspecified {
				t.Errorf("ResumePolicy is ResumeUnspecified (the zero value); "+
					"RegisterOp would reject %q at server startup", job.ID())
			}
			if p.Liveness == opsregistry.LivenessUnspecified {
				t.Errorf("Liveness is LivenessUnspecified (the zero value); "+
					"RegisterOp would reject %q at server startup", job.ID())
			}
			if p.Timeout <= 0 {
				t.Errorf("Timeout is %v; a non-positive timeout means the registry "+
					"default silently applies instead of the declared 4h", p.Timeout)
			}
			if len(p.Capabilities) == 0 {
				t.Errorf("Capabilities is empty; every job reached through the bridge " +
					"holds library read+write today, so empty is a regression")
			}
		})
	}
}

// TestPolicyIsBehaviourPreservingVersusTheBridge pins PR-1's central claim: that
// these declarations change nothing, because they restate what
// internal/server/maintenance_job_op.go already hardcodes for all 37 jobs.
//
// The documented exceptions are listed explicitly rather than skipped, so that a
// job quietly drifting off the bridge's policy fails here instead of being
// discovered later as an unexplained behaviour change.
//
// The one deliberate departure is the resume policy: DefaultPolicy() is
// ResumeRequeue since 2026-12-07 (the bridge's was ResumeDrop), because every job
// must survive a service restart and a default-policy job is idempotent, so it
// re-runs from the start.
func TestPolicyIsBehaviourPreservingVersusTheBridge(t *testing.T) {
	// What the bridge hardcodes (maintenance_job_op.go:38-42), except the resume
	// policy, which is DefaultPolicy()'s ResumeRequeue (the bridge's ResumeDrop
	// until 2026-12-07).
	const (
		bridgeResume         = opsregistry.ResumeRequeue
		bridgeLiveness       = opsregistry.LivenessManual
		bridgeConcurrencyKey = ""
	)

	// The only jobs permitted to differ, and in the only field they may differ in.
	wantResumeOverride := map[string]opsregistry.ResumePolicy{
		"backfill-file-hashes":      opsregistry.ResumeRestart,
		"recompute-book-aggregates": opsregistry.ResumeRestart,
		"retention-and-hygiene":     opsregistry.ResumeRestart,
		// Added 2026-08-23. These five declared CanResume()==true while returning
		// the bridge's ResumeDrop; they were resumed by server.resumeLegacyOp's
		// default branch off the v1 row, so the declaration never had to be right.
		// Retiring the v1 op minter deleted that branch and left them not resuming
		// at all, so the policy now has to say what actually happens.
		"bulk-deluge-import":      opsregistry.ResumeRestart,
		"cleanup-empty-folders":   opsregistry.ResumeRestart,
		"refetch-missing-authors": opsregistry.ResumeRestart,
		"scan-composer-tags":      opsregistry.ResumeRestart,
	}

	// The only jobs permitted to declare a ConcurrencyKey, and the key.
	// merge-chapter-groups JOINS library.scan's key (added 2026-09-19): the
	// owner's standing rule is that nothing applies to the library during a
	// scan, and sharing the key is what makes the registry serialize the two.
	// It never changes library.scan's own key.
	//
	// repoint-version-primary briefly joined it too (2026-09-20) and was reverted
	// the same day: ConcurrencyKey is ONE field, and internal/server's
	// TestMaintenanceOpSerializesAgainstItself requires every maintenance def's
	// key to be DISTINCT, so joining the lane meant giving up self-exclusion.
	// That job now takes the derived per-job key and re-asserts library_state
	// inside its write closures instead — see its Policy() doc.
	wantKeyOverride := map[string]string{
		"merge-chapter-groups": "library.scan",
	}

	jobs := maintenance.All()
	if len(jobs) == 0 {
		t.Fatal("no maintenance jobs registered; this test would pass vacuously")
	}
	seenKeyOverrides := 0

	seenOverrides := 0
	for _, job := range jobs {
		t.Run(job.ID(), func(t *testing.T) {
			p := job.Policy()

			if p.Liveness != bridgeLiveness {
				t.Errorf("Liveness = %v, want %v (the bridge's value); PR-1 is "+
					"behaviour-preserving and does not change liveness", p.Liveness, bridgeLiveness)
			}
			wantKey, keyOverride := wantKeyOverride[job.ID()]
			if !keyOverride {
				wantKey = bridgeConcurrencyKey
			} else {
				seenKeyOverrides++
			}
			if p.ConcurrencyKey != wantKey {
				t.Errorf("ConcurrencyKey = %q, want %q; a declared key is a behaviour change "+
					"and must be listed in wantKeyOverride with its reason",
					p.ConcurrencyKey, wantKey)
			}

			want, isOverride := wantResumeOverride[job.ID()]
			if !isOverride {
				want = bridgeResume
			}
			if p.ResumePolicy != want {
				t.Errorf("ResumePolicy = %v, want %v", p.ResumePolicy, want)
			}
			if isOverride {
				seenOverrides++
			}
		})
	}

	if seenKeyOverrides != len(wantKeyOverride) {
		t.Errorf("matched %d of %d declared ConcurrencyKey overrides", seenKeyOverrides, len(wantKeyOverride))
	}
	if seenOverrides != len(wantResumeOverride) {
		t.Errorf("matched %d of %d declared resume overrides; a job ID in "+
			"wantResumeOverride does not exist, so its override is not being checked",
			seenOverrides, len(wantResumeOverride))
	}
}

// TestPolicyAgreesWithCanResume documents the exact permitted disagreements between
// the old CanResume() bool and the new Policy().ResumePolicy, so the gap is a
// reviewed decision rather than an accident.
//
// resumeLegacyOp no longer exists: retiring the v1 op minter deleted the branch
// that gated on CanResume(), so CanResume() is now purely advisory and Policy() is
// the only thing that resumes anything. That makes a disagreement worse than it
// used to be, not better — a job claiming CanResume() with ResumeDrop simply never
// resumes, and nothing reports it.
//
// A job that keeps no checkpoint (CanResume()==false) re-runs from zero after a
// restart: ResumeRequeue, not ResumeDrop (ResumeDrop until 2026-12-07; every job
// must survive a service restart) and not ResumeRestart, which claims a resume
// from a checkpoint the job does not keep.
func TestPolicyAgreesWithCanResume(t *testing.T) {
	// Deliberately EMPTY, and kept rather than deleted so that reintroducing the
	// disagreement requires naming the job and writing down why.
	//
	// It held five jobs until 2026-08-23, all on the reasoning that a dry_run:true
	// job could not take ResumeRequeue because server.resumeV2Op re-enqueues with
	// nil params. All five now take ResumeRestart, which updates the row in place
	// and so never reconstructs params at all; see the Policy() comment on any of
	// them for why the original blocker no longer applies.
	gatedByDryRun := map[string]bool{}

	jobs := maintenance.All()
	if len(jobs) == 0 {
		t.Fatal("no maintenance jobs registered; this test would pass vacuously")
	}

	resumable, gated := 0, 0
	for _, job := range jobs {
		p := job.Policy()
		dropped := p.ResumePolicy == opsregistry.ResumeDrop

		switch {
		case job.CanResume() && dropped:
			resumable++
			if !gatedByDryRun[job.ID()] {
				t.Errorf("%s: CanResume()==true but ResumePolicy==ResumeDrop, and it is "+
					"not one of the documented dry_run-gated jobs. Either give it a real "+
					"resume policy or add it to gatedByDryRun with a reason.", job.ID())
			} else {
				gated++
			}
		case job.CanResume():
			resumable++
		case !job.CanResume() && p.ResumePolicy != opsregistry.ResumeRequeue:
			t.Errorf("%s: CanResume()==false but ResumePolicy==%v; a job that keeps no "+
				"checkpoint must re-run from zero after a restart (ResumeRequeue)", job.ID(), p.ResumePolicy)
		}
	}

	if want := 7; resumable != want {
		t.Errorf("jobs with CanResume()==true = %d, want %d", resumable, want)
	}
	if want := len(gatedByDryRun); gated != want {
		t.Errorf("dry_run-gated jobs matched = %d, want %d; an ID in gatedByDryRun "+
			"does not exist or no longer reports CanResume()==true", gated, want)
	}
}
