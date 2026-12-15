// file: internal/books/invite_accept_list_boot_test.go
// guid: 90b3e7d1-2c58-4a46-8e19-f4a6d35b0c72

package books

import (
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// The accepted-invites list is read from the accept rows (F4-08 B10x2), through a
// real boot of a fresh install: accepts made under core, each with what the
// guest-policy sync did (or failed to do) joined by invite id. HEAD's own
// accepts, carried by the cutover, are past the R3 upgrade floor.

// acServed is the list as the admin gets it, one generic map per row so a member the
// view should not have, or lacks, is visible.
func acServed(t *testing.T, e *gpEnv, addr *int) []map[string]any {
	t.Helper()
	*addr++
	code, raw, body := acceptedList(t, e.runningApp, "", e.admin, "192.0.2."+strconv.Itoa(120+*addr)+":41000")
	require.Equal(t, http.StatusOK, code, body)
	var rows []map[string]any
	require.NoError(t, json.Unmarshal(raw, &rows), body)
	require.NotNil(t, rows, "accepted must be [] and never null: %s", body)
	return rows
}

func acServedBy(t *testing.T, rows []map[string]any, username string) map[string]any {
	t.Helper()
	for _, r := range rows {
		if r["username"] == username {
			return r
		}
	}
	t.Fatalf("no row for %s in %v", username, rows)
	return nil
}

func acKeys(m map[string]any) []string {
	var ks []string
	for k := range m {
		ks = append(ks, k)
	}
	slices.Sort(ks)
	return ks
}

func TestInviteAcceptList_FullBoot(t *testing.T) {
	e := acBoot(t)
	var addr int

	// An accept with no address: the guest-policy concern records nothing for it, so
	// only the accept row can show it.
	t.Run("02_an_accept_with_no_address_is_listed", func(t *testing.T) {
		_, tok := e.invite(t, e.admin, "harvey.dent", "")
		e.accept(t, tok)
		r := acServedBy(t, acServed(t, e, &addr), "harvey.dent")
		assert.Equal(t, acAcceptedUserID(t, e, "harvey.dent"), r["accepted_user_id"])
		assert.Equal(t, []string{"accepted_at", "accepted_user_id", "username"}, acKeys(r), "an accept with no address has no other member (HEAD's omitempty)")
	})

	// The accept time is core's, the sync's is later, and the two are reported
	// separately: accepted_at is when the guest accepted, guest_policy_at when the
	// sync reported. The sync is held for far longer than clock noise.
	t.Run("03_accepted_at_is_the_accept_time_not_the_sync_time", func(t *testing.T) {
		id, tok := e.invite(t, e.admin, "will.magnus", acWill)
		e.markDelivered(t, id)
		e.cf.mu.Lock()
		e.accept(t, tok)
		const held = 400 * time.Millisecond
		time.Sleep(held)
		e.cf.mu.Unlock()
		e.waitOutcome(t, id, database.InviteGuestPolicyAdded)

		r := acServedBy(t, acServed(t, e, &addr), "will.magnus")
		created := acCoreUser(t, e, acAcceptedUserID(t, e, "will.magnus")).CreatedAt
		var at, gpAt time.Time
		require.NoError(t, at.UnmarshalJSON([]byte(strconv.Quote(r["accepted_at"].(string)))))
		require.NoError(t, gpAt.UnmarshalJSON([]byte(strconv.Quote(r["guest_policy_at"].(string)))))
		assert.True(t, at.Equal(created), "accepted_at = %v, the accept's own time = %v", at, created)
		assert.GreaterOrEqual(t, gpAt.Sub(at), held-50*time.Millisecond, "guest_policy_at %v is not the later sync time against accepted_at %v", gpAt, at)
		assert.Equal(t, database.InviteGuestPolicyAdded, r["guest_policy_status"])
		assert.Equal(t, database.InviteEmailBound, r["email_binding"])
		assert.Equal(t, database.InviteSSOGranted, r["sso_grant"])
	})

	// A failed sync does not cost the accept its place in the list: it is there with
	// the failure the sync recorded.
	t.Run("04_a_sync_failure_still_lists_the_accept", func(t *testing.T) {
		e.cf.setFail(true)
		t.Cleanup(func() { e.cf.setFail(false) })
		id, tok := e.invite(t, e.admin, "luke.fox", "luke.fox@example.test")
		e.markDelivered(t, id)
		e.accept(t, tok)
		o := e.waitOutcome(t, id, database.InviteGuestPolicyFailed)
		r := acServedBy(t, acServed(t, e, &addr), "luke.fox")
		assert.Equal(t, database.InviteGuestPolicyFailed, r["guest_policy_status"])
		assert.Equal(t, o.Detail, r["guest_policy_detail"])
		assert.Equal(t, database.InviteEmailBound, r["email_binding"])
	})

	// An accept the sync has not reported on yet is listed with no sync members at
	// all, as HEAD listed an invite before its sync recorded anything.
	t.Run("05_an_accept_with_no_outcome_yet_has_no_sync_members", func(t *testing.T) {
		_, tok := e.invite(t, e.admin, "oswald.cobblepot", "")
		e.accept(t, tok)
		r := acServedBy(t, acServed(t, e, &addr), "oswald.cobblepot")
		for _, k := range []string{"guest_policy_status", "guest_policy_detail", "guest_policy_at"} {
			assert.NotContains(t, r, k)
		}
	})

	t.Run("06_the_read_writes_nothing", func(t *testing.T) {
		ps := database.AsPebbleStore(e.store)
		before, err := ps.ListInviteAcceptsSince(time.Time{})
		require.NoError(t, err)
		for range 3 {
			acServed(t, e, &addr)
		}
		after, err := ps.ListInviteAcceptsSince(time.Time{})
		require.NoError(t, err)
		assert.Equal(t, before, after)
	})
}
