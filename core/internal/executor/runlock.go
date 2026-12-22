// file: core/internal/executor/runlock.go
// guid: 1580e58a-8cf6-477c-b6ad-e814efabb5b6

package executor

// runLock is a mutex held across a ledger write, retry backoff included. It is
// a channel, not a sync.Mutex, because synctest counts a goroutine blocked on a
// channel as idle and one blocked on a mutex as busy: with a mutex, a writer
// waiting for a holder that sleeps in storage.RetryOnConflict stops a bubble's
// clock, and the sleep never ends.
type runLock chan struct{}

func newRunLock() runLock { return make(runLock, 1) }

func (l runLock) Lock()   { l <- struct{}{} }
func (l runLock) Unlock() { <-l }
