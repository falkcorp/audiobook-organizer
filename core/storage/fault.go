// file: core/storage/fault.go
// version: 0.1.0
// guid: d5c0a7e4-39b1-4f6e-8a2d-71e9c3b04f5a
// last-edited: 2026-11-28

package storage

import (
	"context"
	"errors"
	"io/fs"
	"syscall"
)

// FaultKind is the closed token for the class of a failure of the store, told
// apart by what the operator can do about it: free disk (no_space), look at the
// device (io), fix a mode (permission, read_only), raise a limit (too_large).
// It goes through the sentinels the standard library and this package expose,
// never through the error's text, so a caller can log or store the class
// without quoting a value the store rejected. A failure of no listed class is
// "error". Callers with classes of their own (the outbox's undecodable row, a
// fenced write) test those first and delegate the rest here.
func FaultKind(err error) string {
	switch {
	case errors.Is(err, ErrConflict):
		return "conflict"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, syscall.ENOSPC), errors.Is(err, syscall.EDQUOT):
		return "no_space"
	case errors.Is(err, syscall.EIO):
		return "io"
	case errors.Is(err, fs.ErrPermission):
		return "permission"
	case errors.Is(err, ErrClosed), errors.Is(err, fs.ErrClosed):
		return "closed"
	case errors.Is(err, ErrReadOnly):
		return "read_only"
	case errors.Is(err, ErrBatchTooLarge):
		return "too_large"
	}
	return "error"
}
