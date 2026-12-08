// file: core/internal/executor/idempotency_principal_test.go
// version: 1.0.0
// guid: 3b9e5d27-6a41-4f08-b2c7-d84a1e6f9035
// last-edited: 2026-11-28

package executor

import (
	"testing"

	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
)

// TestIdempotency_ReplayIsHandedOnlyToTheSamePrincipal: a key first used by one
// principal names that principal's run. A replay by the same actor holding the
// same grants is handed the run, as before. Another actor, or the same actor under
// other grants, is refused with ErrIdempotencyConflict and nothing is staged: a key
// is a bearer token for a run, and the executor must not let it carry one
// principal's run (and so its checked set) to another.
func TestIdempotency_ReplayIsHandedOnlyToTheSamePrincipal(t *testing.T) {
	const key = "robin-sweep-0001"
	start := func(h *harness, who string, perms ...rbac.Permission) (tasks.RunRef, error) {
		return h.x.Start(asUser(who, perms...), "gotham.stakeout", tasks.StartRequest{Mode: tasks.ModeRequestLive, IdempotencyKey: key})
	}
	newH := func(t *testing.T) *harness {
		return newHarness(t, []tasks.Definition{taskDef("gotham.stakeout", okBody)}, func(o *Options) { withPrincipal(o) })
	}
	t.Run("the same principal replays", func(t *testing.T) {
		h := newH(t)
		first, err := start(h, "selina", "gotham:run")
		if err != nil {
			t.Fatal(err)
		}
		again, err := start(h, "selina", "gotham:run")
		if err != nil || !again.Existing || again.ID != first.ID {
			t.Fatalf("replay = %+v, %v, want the first run %s existing", again, err, first.ID)
		}
	})
	t.Run("another actor with the same grants", func(t *testing.T) {
		h := newH(t)
		first, err := start(h, "selina", "gotham:run")
		if err != nil {
			t.Fatal(err)
		}
		got, err := start(h, "catwoman", "gotham:run")
		if !isErr(err, ErrIdempotencyConflict) || got.ID != "" {
			t.Fatalf("another actor's replay = %+v, %v, want ErrIdempotencyConflict and no run", got, err)
		}
		if n := h.count("gotham.stakeout"); n != 1 {
			t.Errorf("%d runs of the kind after the refusal, want only %s", n, first.ID)
		}
	})
	t.Run("the same actor under other grants", func(t *testing.T) {
		h := newH(t)
		first, err := start(h, "selina", "gotham:run")
		if err != nil {
			t.Fatal(err)
		}
		got, err := start(h, "selina", "gotham:run", "core:audit.view")
		if !isErr(err, ErrIdempotencyConflict) || got.ID != "" {
			t.Fatalf("a replay under wider grants = %+v, %v, want ErrIdempotencyConflict and no run", got, err)
		}
		if n := h.count("gotham.stakeout"); n != 1 {
			t.Errorf("%d runs of the kind after the refusal, want only %s", n, first.ID)
		}
	})
}
