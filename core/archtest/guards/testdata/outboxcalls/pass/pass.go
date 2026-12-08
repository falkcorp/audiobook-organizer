// file: core/archtest/guards/testdata/outboxcalls/pass/pass.go
// version: 1.0.0
// guid: 5e8c1a73-b0d4-4926-9f2a-d7c36e4b81a0
// last-edited: 2026-11-28

// Package pass uses the outbox transaction and the executor without calling
// either pinned function.
package pass

import (
	"github.com/falkcorp/mediacore/outbox"
	"github.com/falkcorp/mediacore/storage"
)

// batch reads the relay batch, which is not a start.
func batch(tx *outbox.Tx) *storage.Batch { return tx.Batch() }
