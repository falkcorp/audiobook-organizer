// file: core/backup/progress_test.go
// guid: e22192f8-2ebd-49b4-a3f7-7c9894dfed61

package backup_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/falkcorp/mediacore/backup"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/tasks/taskstest"
)

// reportLog is a run that records what the watchdog and the person see: the
// liveness reports under each status line, in order.
type reportLog struct {
	*taskstest.FakeRun
	mu      sync.Mutex
	notes   []string
	touches map[string]int
	onTouch func(note string)
}

func newReportLog(kind tasks.Kind) *reportLog {
	return &reportLog{FakeRun: taskstest.NewFakeRun(context.Background(), kind), touches: map[string]int{}}
}

func (r *reportLog) Note(msg string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.notes = append(r.notes, msg)
}

func (r *reportLog) Touch() {
	r.mu.Lock()
	note := ""
	if n := len(r.notes); n > 0 {
		note, _, _ = strings.Cut(r.notes[n-1], ":")
	}
	r.touches[note]++
	hook := r.onTouch
	r.mu.Unlock()
	if hook != nil {
		hook(note)
	}
}

// The executor stops a run that is silent for a sixth of its time limit, so
// every step that reads or writes the archive's bytes must report.
func TestBackupTasksReportWhileBytesMove(t *testing.T) {
	e := newEnv(t)
	check := func(name string, r *reportLog, steps ...string) {
		t.Helper()
		for _, s := range steps {
			if r.touches[s] == 0 {
				t.Errorf("%s reported nothing during %q; notes %q, reports %v", name, s, r.notes, r.touches)
			}
		}
	}
	verify := []string{"Checking the archive's checksum", "Checking the archive's files"}

	r := newReportLog(backup.KindCreate)
	if _, err := backup.TaskCreate(e.svc, tasks.NewRC(r), backup.CreateParams{}); err != nil {
		t.Fatal(err)
	}
	check("create", r, append(verify, "Hashing the files to back up", "Writing the archive")...)
	tenths := 0
	for _, n := range r.notes {
		if strings.HasPrefix(n, "Writing the archive: ") && strings.HasSuffix(n, "%)") {
			tenths++
		}
	}
	if tenths == 0 || tenths > 9 {
		t.Errorf("the archive step noted its amount %d times, want 1 to 9: %q", tenths, r.notes)
	}

	r = newReportLog(backup.KindVerify)
	if _, err := backup.TaskVerify(e.svc, tasks.NewRC(r), backup.Empty{}); err != nil {
		t.Fatal(err)
	}
	check("verify", r, verify...)
}

// The clean-up of what killed runs left touches neither a finished archive nor
// the partial file of a run that is still writing.
func TestCreateBesideARunningCreateLeavesItsFiles(t *testing.T) {
	e := newEnv(t)
	done := e.create("manual")
	r := newReportLog(backup.KindCreate)
	var once sync.Once
	tried := false
	r.onTouch = func(note string) {
		if note != "Writing the archive" {
			return
		}
		once.Do(func() {
			tried = true
			if _, err := e.svc.Create(context.Background(), backup.CreateOptions{}); !errors.Is(err, backup.ErrBackupInProgress) {
				t.Errorf("a second create = %v, want ErrBackupInProgress", err)
			}
			if m, _ := filepath.Glob(filepath.Join(e.backupDir, "*create-*.partial")); len(m) != 1 {
				t.Errorf("partial files of the running create = %v, want its one", m)
			}
		})
	}
	res, err := backup.TaskCreate(e.svc, tasks.NewRC(r), backup.CreateParams{})
	if err != nil || !res.Verified || !tried {
		t.Fatalf("create = %+v, %v, second create tried %v", res, err, tried)
	}
	if _, err := os.Stat(e.path(done)); err != nil {
		t.Fatalf("the finished archive is gone: %v", err)
	}
	if _, err := e.svc.Verify(context.Background(), done.ID, backup.VerifyOpen); err != nil {
		t.Fatalf("the finished archive no longer verifies: %v", err)
	}
}
