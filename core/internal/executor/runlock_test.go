// file: core/internal/executor/runlock_test.go
// guid: 49812d48-21eb-4ef4-97a5-4c5e41ed32f3

package executor

import (
	"testing"
	"testing/synctest"
	"time"
)

// A holder that sleeps wakes while another goroutine waits for the lock, under
// a fake clock too.
func TestRunLock_AWaiterDoesNotStopAFakeClock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newRunLock()
		l.Lock()
		got := make(chan struct{})
		go func() {
			l.Lock()
			close(got)
			l.Unlock()
		}()
		time.Sleep(time.Second)
		select {
		case <-got:
			t.Fatal("two holders at once")
		default:
		}
		l.Unlock()
		<-got
	})
}
