// file: internal/repairs/owner_grant_test.go
// guid: 455c0c34-e6c3-4bed-9a59-b963803cee4d

package repairs

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/mediacore/tasks"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
)

const grantOwner = "alfred@example.test"

func testGrant() OwnerGrant {
	return OwnerGrant{UserID: "u-alfred", OwnerEmail: grantOwner, FixerID: "owner-fx", PlanRun: "plan-1", RowID: "own"}
}

func testRedeemer() OwnerRedeemer {
	return OwnerRedeemer{Run: "run-1", PlanRun: "plan-1", FixerID: "owner-fx", ActorUserID: "u-alfred"}
}

func newTestGrants() (*OwnerGrants, *string) {
	email := grantOwner
	g := NewOwnerGrants(func() string { return email })
	g.bindWait = 20 * time.Millisecond
	return g, &email
}

func TestOwnerGrants_RedeemedOnceByItsRun(t *testing.T) {
	s, _ := newTestGrants()
	p, err := s.Issue(testGrant())
	require.NoError(t, err)
	p.Bind("run-1")

	// Another run cannot use it, nor burn it.
	other := testRedeemer()
	other.Run = "run-2"
	g, why := s.Redeem(t.Context(), other)
	require.Nil(t, g)
	require.Contains(t, why, "another run")

	g, why = s.Redeem(t.Context(), testRedeemer())
	require.Empty(t, why)
	require.Equal(t, testGrant(), *g)

	// A resumed attempt of the same run finds nothing.
	g, why = s.Redeem(t.Context(), testRedeemer())
	require.Nil(t, g)
	require.Empty(t, why)
}

func TestOwnerGrants_Refusals(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(who *OwnerRedeemer, s *OwnerGrants, email *string)
		want   string
	}{
		"another fixer":       {func(w *OwnerRedeemer, _ *OwnerGrants, _ *string) { w.FixerID = "x" }, "another fixer"},
		"another user":        {func(w *OwnerRedeemer, _ *OwnerGrants, _ *string) { w.ActorUserID = "u-joker" }, "another user"},
		"no user":             {func(w *OwnerRedeemer, _ *OwnerGrants, _ *string) { w.ActorUserID = "" }, "another user"},
		"owner_email changed": {func(_ *OwnerRedeemer, _ *OwnerGrants, e *string) { *e = "bruce@example.test" }, "owner_email"},
		"owner_email unset":   {func(_ *OwnerRedeemer, _ *OwnerGrants, e *string) { *e = "" }, "owner_email"},
		"expired": {func(_ *OwnerRedeemer, s *OwnerGrants, _ *string) {
			s.now = func() time.Time { return time.Now().Add(ownerGrantTTL + time.Minute) }
		}, "expired"},
	} {
		t.Run(name, func(t *testing.T) {
			s, email := newTestGrants()
			p, err := s.Issue(testGrant())
			require.NoError(t, err)
			p.Bind("run-1")
			who := testRedeemer()
			tc.change(&who, s, email)
			g, why := s.Redeem(t.Context(), who)
			require.Nil(t, g)
			require.Contains(t, why, tc.want)
			// Refused and spent.
			g, why = s.Redeem(t.Context(), testRedeemer())
			require.Nil(t, g)
			require.Empty(t, why)
		})
	}
}

func TestOwnerGrants_IssueRules(t *testing.T) {
	s, email := newTestGrants()
	for name, change := range map[string]func(*OwnerGrant){
		"no user":  func(g *OwnerGrant) { g.UserID = "" },
		"no fixer": func(g *OwnerGrant) { g.FixerID = "" },
		"no plan":  func(g *OwnerGrant) { g.PlanRun = "" },
		"no row":   func(g *OwnerGrant) { g.RowID = "" },
		"no email": func(g *OwnerGrant) { g.OwnerEmail = "" },
		"not him":  func(g *OwnerGrant) { g.OwnerEmail = "joker@example.test" },
	} {
		g := testGrant()
		change(&g)
		_, err := s.Issue(g)
		require.Error(t, err, name)
	}
	p, err := s.Issue(testGrant())
	require.NoError(t, err)
	_, err = s.Issue(testGrant())
	require.ErrorIs(t, err, ErrOwnerGrantPending)
	p.Revoke()
	_, err = s.Issue(testGrant())
	require.NoError(t, err)
	*email = ""
	_, err = s.Issue(testGrant())
	require.Error(t, err)

	var none *OwnerGrants
	_, err = none.Issue(testGrant())
	require.Error(t, err)
	g, why := none.Redeem(t.Context(), testRedeemer())
	require.Nil(t, g)
	require.Empty(t, why)
}

// Core can start the run before the handler has bound the grant: the run waits,
// for a bounded time.
func TestOwnerGrants_WaitsForTheBind(t *testing.T) {
	s, _ := newTestGrants()
	s.bindWait = time.Minute
	p, err := s.Issue(testGrant())
	require.NoError(t, err)
	go func() {
		time.Sleep(10 * time.Millisecond)
		p.Bind("run-1")
	}()
	g, why := s.Redeem(t.Context(), testRedeemer())
	require.Empty(t, why)
	require.NotNil(t, g)

	s.bindWait = time.Millisecond
	_, err = s.Issue(testGrant())
	require.NoError(t, err)
	g, why = s.Redeem(t.Context(), testRedeemer())
	require.Nil(t, g)
	require.Contains(t, why, "never bound")

	s.bindWait = time.Minute
	_, err = s.Issue(testGrant())
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	g, why = s.Redeem(ctx, testRedeemer())
	require.Nil(t, g)
	require.Contains(t, why, "stopped")
}

// ownerKit is a kit over ownerFixer with a journal and a grant store. The fake
// run is by user "bruce" and the plan is "plan-1".
func ownerKit(t *testing.T) (*kit, *memStore, *ownerFixer, *creditFake, *OwnerGrants) {
	t.Helper()
	s := newMemStore()
	for _, id := range []string{"own", "manual", "fix"} {
		s.add(id, id, "/lib/A/"+id+"/x.m4b", nil)
	}
	f, j := &ownerFixer{s: s}, &creditFake{}
	kt := newKit(t, s, f)
	kt.k.deps.NewWriter = func(_ context.Context, run tasks.RunID, f Fixer) (*Writer, error) {
		return NewWriter(s, s, f.ID(), "bulk_update", "rp-").WithJournal(nil, j, string(run)), nil
	}
	grants, _ := newTestGrants()
	kt.k.deps.OwnerGrants = grants
	kt.plan(t.Context())
	return kt, s, f, j, grants
}

func (kt *kit) click(t *testing.T, grants *OwnerGrants, row string) {
	t.Helper()
	g := testGrant()
	g.UserID, g.RowID = "bruce", row
	p, err := grants.Issue(g)
	require.NoError(t, err)
	p.Bind(tasks.RunID("fake-" + string(kt.kind())))
}

func ownerNotes(j *creditFake) []*database.OperationChange {
	var out []*database.OperationChange
	for i := range j.journal {
		if c := &j.journal[i]; c.ChangeType == undo.ChangeTypeRepairOwnerApply {
			out = append(out, &j.journal[i])
		}
	}
	return out
}

func TestRepairsKinds_OwnerApplyWritesTheRowAndItsNote(t *testing.T) {
	kt, s, f, j, grants := ownerKit(t)
	kt.click(t, grants, "own")
	res := kt.apply(t.Context(), []string{"own"})
	require.Equal(t, []string{"own"}, res.Applied, "%+v", res)
	require.Equal(t, "own (done)", s.title("own"))
	require.Equal(t, map[string]bool{"replan:own": true, "apply:own": true}, f.marked)

	notes := ownerNotes(j)
	require.Len(t, notes, 1)
	require.Same(t, &j.journal[0], notes[0], "the note comes before the fixer's first write")
	require.Equal(t, "own", notes[0].BookID)
	var note ownerApplyNote
	require.NoError(t, json.Unmarshal([]byte(notes[0].NewValue), &note))
	require.Equal(t, ownerApplyNote{UserID: "bruce", AuthMethod: "cf_access", FixerID: "owner-fx", RowID: "own", Reason: "content proven"}, note)
}

// The approval covers one row: every other owner-only or held row of the run,
// and the same row in a run nobody clicked for, stays unwritten.
func TestRepairsKinds_OwnerRowNeedsItsOwnClick(t *testing.T) {
	for name, tc := range map[string]struct {
		click string // "" for none
		rows  []string
		want  []string
	}{
		"no click":                      {"", []string{"own", "manual", "fix"}, []string{"fix"}},
		"a click on another row":        {"fix-2", []string{"own"}, nil},
		"a click does not lift another": {"own", []string{"own", "manual"}, []string{"own"}},
		"a held row not offered to him": {"manual", []string{"manual"}, nil},
		"a row anyone may apply":        {"fix", []string{"fix"}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			kt, s, _, _, grants := ownerKit(t)
			if tc.click != "" {
				kt.click(t, grants, tc.click)
			}
			res := kt.apply(t.Context(), tc.rows)
			require.Equal(t, tc.want, res.Applied, "%+v", res)
			for _, id := range []string{"own", "manual"} {
				if len(tc.want) == 0 || id != tc.want[0] {
					require.Equal(t, id, s.title(id))
				}
			}
		})
	}
}

// A second attempt of the run finds the approval spent.
func TestRepairsKinds_OwnerApplyIsNotRepeatedByAResume(t *testing.T) {
	kt, s, _, _, grants := ownerKit(t)
	kt.click(t, grants, "own")
	require.Equal(t, []string{"own"}, kt.apply(t.Context(), []string{"own"}).Applied)
	_, err := NewWriter(s, s, "t", "t", "t-").Modify("own", func(b *database.Book) error { b.Title = "own"; return nil })
	require.NoError(t, err)
	kt.w = &fakeTaskWriter{} // the marks are gone too
	require.Empty(t, kt.apply(t.Context(), []string{"own"}).Applied)
	require.Equal(t, "own", s.title("own"))
}

func TestRepairsKinds_OwnerApplyWithoutItsNoteWritesNothing(t *testing.T) {
	kt, s, _, j, grants := ownerKit(t)
	kt.k.deps.NewWriter = func(_ context.Context, run tasks.RunID, f Fixer) (*Writer, error) {
		return NewWriter(s, s, f.ID(), "bulk_update", "rp-").WithJournal(nil, failingJournal{j}, string(run)), nil
	}
	kt.click(t, grants, "own")
	res := kt.apply(t.Context(), []string{"own"})
	require.Empty(t, res.Applied)
	require.ErrorContains(t, res.Failed["own"], "nothing written")
	require.Equal(t, "own", s.title("own"))
}

type failingJournal struct{ *creditFake }

func (failingJournal) CreateOperationChange(*database.OperationChange) error {
	return errors.New("disk full")
}
