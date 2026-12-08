// file: internal/organizer/core_backup_test.go
// version: 1.0.0
// guid: fa2fcbbc-d0b6-4e6e-8f74-8a2849eb801a
// last-edited: 2026-12-08

package organizer

import (
	"context"
	"errors"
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
