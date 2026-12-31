// file: internal/server/mcp/tickets_test.go
// guid: 03b6aa74-bf8c-4ecc-8e87-93e8de1acc1b

package mcp

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestTickets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := tickets[int]{most: 2}
		a, _ := s.put("ann", 1)
		_, ok := s.get("bob", a, true)
		require.False(t, ok, "another person's")
		b, _ := s.put("ann", 2)
		other, _ := s.put("bob", 9)
		c, _ := s.put("ann", 3)
		_, ok = s.get("ann", a, false)
		require.False(t, ok, "the oldest made room")
		v, ok := s.get("ann", b, true)
		require.True(t, ok && v == 2)
		_, ok = s.get("ann", b, true)
		require.False(t, ok, "used")
		v, ok = s.get("bob", other, false)
		require.True(t, ok && v == 9)

		time.Sleep(ticketLife + time.Second)
		_, ok = s.get("ann", c, true)
		require.False(t, ok, "expired")
		s.put("ann", 4)
		require.Len(t, s.all, 1, "the expired ones are dropped")

		al := allowance{most: 2}
		require.True(t, al.take("ann"))
		require.True(t, al.take("ann"))
		require.False(t, al.take("ann"))
		require.True(t, al.take("bob"))
		time.Sleep(time.Minute)
		require.True(t, al.take("ann"))
	})
}
