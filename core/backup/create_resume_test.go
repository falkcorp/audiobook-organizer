// file: core/backup/create_resume_test.go
// guid: 6f92e252-5c60-4661-8f17-8b96ad4ae4f3

package backup_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/backup"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/tasks/taskstest"
)

// stopAt ends the run's context when phase starts, as a restart would.
type stopAt struct {
	*taskstest.FakeRun
	phase  string
	cancel context.CancelFunc
}

func (s *stopAt) Phase(name string) func() {
	if name == s.phase {
		s.cancel()
	}
	return func() {}
}

// createRun is one core.backup.create run whose attempts share checkpoints.
type createRun struct {
	t    *testing.T
	e    *env
	fake *taskstest.FakeRun // the last attempt
}

// attempt runs the body once, stopped when phase starts ("" = not stopped).
func (r *createRun) attempt(phase string) (backup.CreateResult, error) {
	r.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	next := taskstest.NewFakeRun(ctx, backup.KindCreate)
	if r.fake != nil {
		if raw, ok := r.fake.CheckpointJSON(""); ok {
			if err := next.SetCheckpoint("", raw); err != nil {
				r.t.Fatal(err)
			}
		}
	}
	r.fake = next
	return backup.TaskCreate(r.e.svc, tasks.NewRC(&stopAt{FakeRun: next, phase: phase, cancel: cancel}), backup.CreateParams{})
}

func (r *createRun) archives() []backup.Archive {
	r.t.Helper()
	list, err := r.e.svc.List(context.Background())
	if err != nil {
		r.t.Fatal(err)
	}
	return list
}

func TestCreateTaskRunsAgainAfterARestart(t *testing.T) {
	if got := tasks.CommonOf(backup.CreateTask(nil)).Resume; got != tasks.ResumeContinue {
		t.Fatalf("core.backup.create resumes as %s: a restart would leave the day without a backup", got)
	}
	for _, phase := range []string{"checkpoint", "checksum", "archive", "verify"} {
		t.Run(phase, func(t *testing.T) {
			e := newEnv(t)
			r := &createRun{t: t, e: e}
			for range 3 {
				if _, err := r.attempt(phase); !errors.Is(err, context.Canceled) {
					t.Fatalf("an attempt stopped at %s: %v", phase, err)
				}
				e.rebuild() // the next process
			}
			res, err := r.attempt("")
			if err != nil || !res.Verified || res.Size == 0 {
				t.Fatalf("the attempt after the restarts = %+v, %v", res, err)
			}
			list := r.archives()
			if len(list) != 1 || list[0].ID != res.ArchiveID || list[0].Verified == nil || !list[0].Verified.OK {
				t.Fatalf("catalogue = %+v, want the run's one verified archive %s", list, res.ArchiveID)
			}
			want := []string{list[0].Name, list[0].Name + backup.ManifestSidecar, list[0].Name + backup.ChecksumSidecar, list[0].Name + backup.VerifySidecar}
			slices.Sort(want)
			if got := e.names(); !slices.Equal(got, want) {
				t.Fatalf("backup directory = %v, want %v", got, want)
			}
		})
	}
}

// The scheduled run's reason survives a restart, whose trigger is no longer
// the schedule's.
func TestResumedCreateKeepsItsReason(t *testing.T) {
	r := &createRun{t: t, e: newEnv(t), fake: taskstest.NewFakeRun(context.Background(), backup.KindCreate)}
	if err := r.fake.SetCheckpoint("", map[string]string{"reason": "schedule"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.attempt(""); err != nil {
		t.Fatal(err)
	}
	if got := r.archives()[0].Manifest.Reason; got != "schedule" {
		t.Fatalf("reason = %q, want schedule", got)
	}
}

// Killed between the archive's name and its sidecars, a run finishes that
// archive instead of writing another.
func TestResumedCreateWritesMissingSidecars(t *testing.T) {
	for _, verify := range []bool{true, false} {
		e := newEnv(t)
		e.settings.VerifyAfterCreate = verify
		r := &createRun{t: t, e: e}
		first, err := r.attempt("")
		if err != nil {
			t.Fatal(err)
		}
		full := filepath.Join(e.backupDir, first.Name)
		for _, suf := range []string{backup.ChecksumSidecar, backup.ManifestSidecar, backup.VerifySidecar} {
			if err := os.Remove(full + suf); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
		}
		res, err := r.attempt("")
		if err != nil || res.ArchiveID != first.ArchiveID || !res.Verified {
			t.Fatalf("verify=%v: resumed = %+v, %v; want %s verified", verify, res, err, first.ArchiveID)
		}
		if n := len(r.archives()); n != 1 {
			t.Fatalf("verify=%v: %d archives, want 1", verify, n)
		}
		if _, err := e.svc.Verify(context.Background(), first.ArchiveID, backup.VerifyOpen); err != nil {
			t.Fatalf("verify=%v: the finished archive does not verify: %v", verify, err)
		}
	}
}

// A published archive that is damaged fails the run; it is not passed over.
func TestResumedCreateReportsADamagedArchive(t *testing.T) {
	e := newEnv(t)
	r := &createRun{t: t, e: e}
	first, err := r.attempt("")
	if err != nil {
		t.Fatal(err)
	}
	full := filepath.Join(e.backupDir, first.Name)
	if err := os.Remove(full + backup.VerifySidecar); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full+backup.ChecksumSidecar, []byte(strings.Repeat("0", 64)+"  x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if res, err := r.attempt(""); !errors.Is(err, backup.ErrChecksumMismatch) || res.Verified {
		t.Fatalf("resumed over a damaged archive = %+v, %v; want ErrChecksumMismatch", res, err)
	}
}

// What killed runs left goes before the space check, whatever its age; an
// upload in progress and other files stay.
func TestCreateRemovesWhatKilledRunsLeft(t *testing.T) {
	e := newEnv(t)
	staging, scratch := filepath.Join(e.dbParent, ".backup-staging"), filepath.Join(e.dbParent, ".backup-verify")
	write := func(p string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	gone := []string{
		filepath.Join(e.backupDir, "gotham_create-01A.partial"), filepath.Join(e.backupDir, "gotham_create-01B.partial"),
		filepath.Join(e.backupDir, "gotham_rewrap-01C.partial"),
		filepath.Join(staging, "01A", "db", "1.sst"), filepath.Join(scratch, "v-1", "1.sst"),
	}
	kept := []string{
		filepath.Join(e.backupDir, "gotham_import-upload1.partial"), filepath.Join(e.backupDir, "arkham_create-01A.partial"),
		filepath.Join(scratch, "keep-me", "1.sst"),
	}
	for _, p := range slices.Concat(gone, kept) {
		write(p)
	}
	// Free space is short until they are gone.
	e.opts.Disk.Avail = func(string) (uint64, error) {
		for _, p := range gone {
			if _, err := os.Stat(p); err == nil {
				return 0, nil
			}
		}
		return 1 << 40, nil
	}
	e.rebuild()
	e.create("schedule")
	for _, p := range kept {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s was removed: %v", p, err)
		}
	}
}

func TestLastSuccess(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	check := func(why string, want time.Time, wantOK bool) {
		t.Helper()
		at, ok, err := e.svc.LastSuccess(ctx)
		if err != nil || ok != wantOK || !at.Equal(want) {
			t.Fatalf("%s: LastSuccess = %v %v %v, want %v %v", why, at, ok, err, want, wantOK)
		}
	}
	check("no archive", time.Time{}, false)
	old, newer := e.create("schedule"), e.create("schedule")
	check("two archives", newer.CreatedAt, true)
	if err := os.Remove(e.path(newer) + backup.VerifySidecar); err != nil {
		t.Fatal(err)
	}
	check("the newest never verified", old.CreatedAt, true)
	e.settings.VerifyAfterCreate = false
	check("verification off", newer.CreatedAt, true)
	if err := os.WriteFile(e.path(newer)+backup.ChecksumSidecar, []byte(strings.Repeat("0", 64)+"  x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Verify(ctx, newer.ID, backup.VerifyChecksum); err == nil {
		t.Fatal("a wrong checksum verified")
	}
	check("the newest failed verification", old.CreatedAt, true)
}
