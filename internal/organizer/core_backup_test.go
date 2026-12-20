// file: internal/organizer/core_backup_test.go
// guid: fa2fcbbc-d0b6-4e6e-8f74-8a2849eb801a

package organizer

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/logger"
	corebackup "github.com/falkcorp/mediacore/backup"
)

// fakeEnsurer records the Ensure call and answers with its fields.
type fakeEnsurer struct {
	calls   int
	maxAge  time.Duration
	reason  string
	archive corebackup.Archive
	created bool
	err     error
	block   bool // wait for ctx before answering
}

func (f *fakeEnsurer) Ensure(ctx context.Context, maxAge time.Duration, reason string) (corebackup.Archive, bool, error) {
	f.calls++
	f.maxAge, f.reason = maxAge, reason
	if f.block {
		<-ctx.Done()
		return corebackup.Archive{}, false, ctx.Err()
	}
	return f.archive, f.created, f.err
}

func withEnsurer(t *testing.T, e corebackup.Ensurer) {
	t.Helper()
	SetBackupEnsurer(e)
	t.Cleanup(func() { SetBackupEnsurer(nil) })
}

// TestAutoBackup_IsCoreEnsure: the pre-organize backup is one core backup
// Ensure(ctx, 6h, "pre:books.organize") (05-backup §5B.10), and its method says
// whether core archived or found one fresh enough.
func TestAutoBackup_IsCoreEnsure(t *testing.T) {
	svc := NewService(nil)
	log := logger.New("test")

	f := &fakeEnsurer{archive: corebackup.Archive{Name: "abo_new.tar.zst", Size: 42}, created: true}
	withEnsurer(t, f)
	if got := svc.autoBackup(t.Context(), log); got != backupCreated {
		t.Fatalf("method = %q, want %q", got, backupCreated)
	}
	if f.calls != 1 || f.maxAge != 6*time.Hour || f.reason != "pre:books.organize" {
		t.Fatalf("Ensure calls=%d maxAge=%s reason=%q, want 1, 6h, pre:books.organize", f.calls, f.maxAge, f.reason)
	}
	if err := corebackup.ValidReason(f.reason); err != nil {
		t.Fatalf("the reason core would refuse: %v", err)
	}

	f.created = false
	if got := svc.autoBackup(t.Context(), log); got != backupSkippedRecent {
		t.Fatalf("a fresh archive: method = %q, want %q", got, backupSkippedRecent)
	}

	f.err = errors.New("disk full")
	if got := svc.autoBackup(t.Context(), log); got != backupFailed {
		t.Fatalf("a failed Ensure: method = %q, want %q", got, backupFailed)
	}
}

// TestAutoBackup_NoServiceSkips: a process where books installed no service
// (a disabled backup switch, a test without a kernel) skips the backup rather
// than writing one of its own.
func TestAutoBackup_NoServiceSkips(t *testing.T) {
	withEnsurer(t, nil)
	if got := NewService(nil).autoBackup(t.Context(), logger.New("test")); got != backupNoPath {
		t.Fatalf("method = %q, want %q", got, backupNoPath)
	}
}

// TestAutoBackup_CancelStopsTheArchive: a canceled or stood-down run's ctx
// reaches Ensure, which stops, and the run is reported stopped, not created.
func TestAutoBackup_CancelStopsTheArchive(t *testing.T) {
	f := &fakeEnsurer{block: true}
	withEnsurer(t, f)
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(20*time.Millisecond, cancel)
	if got := NewService(nil).autoBackup(ctx, logger.New("test")); got != backupFailed {
		t.Fatalf("method = %q, want %q", got, backupFailed)
	}
}

// gateEnsurer blocks every Ensure until release is closed and counts calls.
type gateEnsurer struct {
	calls   atomic.Int32
	release chan struct{}
	done    chan struct{}
}

func (g *gateEnsurer) Ensure(context.Context, time.Duration, string) (corebackup.Archive, bool, error) {
	g.calls.Add(1)
	<-g.release
	close(g.done)
	return corebackup.Archive{Name: "abo_bg.tar.zst"}, true, nil
}

// TestAutoBackupInBackground_DoesNotWait: the post-scan hook's backup must not
// hold its folder (and so the whole scan-queue batch) for the minutes an
// archive takes, must outlive the run's context, and starts at most one archive
// however many folders ask at once.
func TestAutoBackupInBackground_DoesNotWait(t *testing.T) {
	g := &gateEnsurer{release: make(chan struct{}), done: make(chan struct{})}
	withEnsurer(t, g)
	svc := NewService(nil)

	ctx, cancel := context.WithCancel(t.Context())
	returned := make(chan struct{})
	go func() {
		svc.autoBackupInBackground(ctx)
		svc.autoBackupInBackground(ctx)
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("autoBackupInBackground waited for the archive")
	}
	cancel() // the run ends; the archive must carry on
	close(g.release)
	select {
	case <-g.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the background archive never finished")
	}
	if n := g.calls.Load(); n != 1 {
		t.Fatalf("Ensure called %d times, want 1", n)
	}
	for backgroundBackupRunning.Load() {
		time.Sleep(time.Millisecond)
	}
}
