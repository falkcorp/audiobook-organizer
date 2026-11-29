// file: core/storage/fault_test.go
// version: 0.1.0
// guid: 0e8b3a61-5d27-4c9f-b1a4-9f6d2e7c3a80
// last-edited: 2026-11-28

package storage

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"
	"testing"
)

// FaultKind names the class of a store failure through sentinels, wrapped or
// joined, and never through text; anything else is "error".
func TestFaultKind_OneClosedTokenPerCause(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"nil", nil, "error"},
		{"plain", errors.New("the Riddler left a clue"), "error"},
		{"text that looks like a class", errors.New("no space left on device"), "error"},
		{"disk full", fmt.Errorf("write wal: %w", syscall.ENOSPC), "no_space"},
		{"disk full under a path error", &fs.PathError{Op: "write", Path: "wal", Err: syscall.ENOSPC}, "no_space"},
		{"quota", syscall.EDQUOT, "no_space"},
		{"io", &fs.PathError{Op: "read", Path: "sst", Err: syscall.EIO}, "io"},
		{"permission", &fs.PathError{Op: "open", Path: "sst", Err: syscall.EACCES}, "permission"},
		{"closed store", fmt.Errorf("get: %w", ErrClosed), "closed"},
		{"closed file", os.ErrClosed, "closed"},
		{"read only", fmt.Errorf("commit: %w", ErrReadOnly), "read_only"},
		{"too large", fmt.Errorf("storage: batch of %d bytes (limit %d): %w", 9, 3, ErrBatchTooLarge), "too_large"},
		{"too large joined", errors.Join(errors.New("the end"), ErrBatchTooLarge), "too_large"},
		{"conflict", ErrConflict, "conflict"},
		{"canceled", context.Canceled, "canceled"},
		{"deadline", fmt.Errorf("commit: %w", context.DeadlineExceeded), "timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := FaultKind(tc.err); got != tc.want {
				t.Fatalf("FaultKind(%v) = %q, want %q", tc.err, got, tc.want)
			}
		})
	}
}
