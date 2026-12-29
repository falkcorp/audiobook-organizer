// file: internal/books/store/pebble_closed.go
// guid: 41c7e9d2-68b5-4f0a-b3d6-9a27f5e01c84

package store

import (
	"errors"
	"fmt"
	"log/slog"

	"github.com/cockroachdb/pebble/v2"
)

// recoverPebbleClosed is a deferred guard for reads and writes that a
// background goroutine can make while the store closes. Pebble PANICS with
// ErrClosed from Get/Set/NewIter/Commit instead of returning an error, which
// would kill the process. It recovers only that sentinel and returns it as an
// error in *errp; any other panic is raised again, so real bugs are not masked.
//
// PebbleActivityStore is the main user: its DB is borrowed from PebbleStore and
// can be closed under an in-flight deferred activity flush.
func recoverPebbleClosed(op string, errp *error) {
	if rec := recover(); rec != nil {
		recErr, ok := rec.(error)
		if !ok || !errors.Is(recErr, pebble.ErrClosed) {
			panic(rec)
		}
		slog.Warn("pebble: access on closed store; returning error instead of panicking (a background writer outlived the store's Close)",
			"op", op, "error", recErr)
		*errp = fmt.Errorf("%s: %w", op, recErr)
	}
}
