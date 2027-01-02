// file: internal/server/keep_alive_test.go
// guid: 9689c911-6c3c-4e45-b6ff-b184b702ad8f

package server

import (
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

// keepAlive ticks while the item works, never after stop, and gives up at its
// limit, so the watchdog still ends an item that hangs for good.
func TestKeepAlive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var n atomic.Int64
		tick := func() { n.Add(1) }
		stop := keepAlive(tick, 30*time.Second, 30*time.Minute)
		time.Sleep(10*time.Minute + time.Second)
		require.EqualValues(t, 20, n.Load())
		stop()
		time.Sleep(time.Hour)
		require.EqualValues(t, 20, n.Load())

		n.Store(0)
		stop = keepAlive(tick, 30*time.Second, 30*time.Minute)
		time.Sleep(3 * time.Hour)
		require.InDelta(t, 60, n.Load(), 1)
		stop()

		keepAlive(tick, time.Second, 0)()
	})
}
