// file: internal/maintenance/jobs/policy_declaration_test.go
// guid: 6d2f8b41-9e73-4c05-a8d6-1b47e903fa25

package jobs_test

import (
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/maintenance"
	_ "github.com/falkcorp/audiobook-organizer/internal/maintenance/jobs"
	"github.com/falkcorp/mediacore/tasks"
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
const wantJobCount = 30

// TestEveryJobDeclaresAUsablePolicy: the compile break from adding Policy()
// guarantees every job AUTHOR was forced to answer, but not that the ANSWER is
// usable: `return maintenance.ExecutionPolicy{}` compiles cleanly and yields no
// resume policy and no timeout. Core refuses the first, but only at server
// startup, which means a failed deploy rather than a failed build.
func TestEveryJobDeclaresAUsablePolicy(t *testing.T) {
	jobs := maintenance.All()
	if len(jobs) != wantJobCount {
		t.Errorf("registered job count = %d, want %d — if a job was added or removed "+
			"deliberately, update wantJobCount; if not, one was silently dropped",
			len(jobs), wantJobCount)
	}
	for _, job := range jobs {
		p := job.Policy()
		if p.ResumePolicy == 0 {
			t.Errorf("%s: no ResumePolicy (the zero value); core refuses the kind at startup", job.ID())
		}
		if p.Timeout <= 0 {
			t.Errorf("%s: Timeout is %v; core's default would silently apply", job.ID(), p.Timeout)
		}
	}
}

// TestPolicyOverridesAreListed: every job runs on DefaultPolicy() except the ones
// named here, so a job quietly drifting off it fails here instead of being
// discovered later as an unexplained behavior change.
//
// No job may use ResumeDrop: every job survives a service restart. Only a job that
// restores a checkpoint may continue from one
// (TestKindShell_ResumeContinueMeansCheckpoint reads that from the code).
func TestPolicyOverridesAreListed(t *testing.T) {
	wantResume := map[string]tasks.ResumePolicy{
		"backfill-file-hashes":      tasks.ResumeContinue,
		"recompute-book-aggregates": tasks.ResumeContinue,
	}
	// merge-chapter-groups JOINS library.scan's key (added 2026-09-19): the
	// owner's standing rule is that nothing applies to the library during a scan,
	// and sharing the key is what serializes the two. It never changes the scan's
	// own key.
	//
	// repoint-version-primary briefly joined it too (2026-09-20) and was reverted
	// the same day: the key is ONE field, so joining the lane meant giving up
	// self-exclusion. That job re-asserts library_state inside its write closures
	// instead; see its Policy() doc.
	wantKey := map[string]string{
		"merge-chapter-groups": "library.scan",
	}

	def := maintenance.DefaultPolicy()
	seen := map[string]bool{}
	for _, job := range maintenance.All() {
		id, p := job.ID(), job.Policy()
		seen[id] = true
		want := def.ResumePolicy
		if r, ok := wantResume[id]; ok {
			want = r
		}
		if p.ResumePolicy != want {
			t.Errorf("%s: ResumePolicy = %v, want %v", id, p.ResumePolicy, want)
		}
		if p.ConcurrencyKey != wantKey[id] {
			t.Errorf("%s: ConcurrencyKey = %q, want %q; a declared key is a behavior change "+
				"and must be listed in wantKey with its reason", id, p.ConcurrencyKey, wantKey[id])
		}
	}
	for id := range wantResume {
		if !seen[id] {
			t.Errorf("wantResume names %q, which is no registered job", id)
		}
	}
	for id := range wantKey {
		if !seen[id] {
			t.Errorf("wantKey names %q, which is no registered job", id)
		}
	}
}

// TestCanResumeCount pins how many jobs advertise can_resume in the maintenance
// job list. CanResume is advisory: Policy() is the only thing that resumes a run.
func TestCanResumeCount(t *testing.T) {
	n := 0
	for _, job := range maintenance.All() {
		if job.CanResume() {
			n++
		}
	}
	if want := 7; n != want {
		t.Errorf("jobs with CanResume()==true = %d, want %d", n, want)
	}
}
