// file: internal/repairs/owner_test.go
// guid: 9d4e2b71-6c38-4a05-8f1e-3b7a5c0d2e96

package repairs

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// ownerFixer lists "own" as an owner row (skipped, owner-applicable) and
// "manual" as a plain manual row; "fix" is an ordinary applicable row. Its
// Apply of "own" writes only under an owner approval naming the row.
type ownerFixer struct {
	s *memStore
	// mu guards marked: RunApply replans and applies rows on parallel
	// RunItems workers, so note runs concurrently.
	mu sync.Mutex
	// marked records, per row, whether Replan or Apply saw the owner-apply
	// marker on ctx for that row (OwnerApplyFor).
	marked map[string]bool
}

func (f *ownerFixer) ID() string          { return "owner-fx" }
func (f *ownerFixer) Title() string       { return "owner" }
func (f *ownerFixer) Description() string { return "test fixer" }
func (f *ownerFixer) Meta() Meta          { return Meta{} }

func (f *ownerFixer) row(id string) Row {
	r := Row{RowID: id, BookIDs: []string{id}, Title: f.s.title(id), Fingerprint: "fp:" + f.s.title(id), Risk: RiskReview}
	switch id {
	case "own":
		r.Skipped, r.SkipReason = SkipITunes, "iTunes tracks this file"
		r.OwnerApplicable, r.OwnerApplyReason, r.OwnerWrites = true, "content proven", []string{"own"}
	case "manual":
		r.Skipped, r.SkipReason = SkipITunes, "iTunes book"
	}
	return r
}

func (f *ownerFixer) Plan(context.Context, json.RawMessage, Reporter) ([]Row, error) {
	return []Row{f.row("own"), f.row("manual"), f.row("fix")}, nil
}

func (f *ownerFixer) Replan(ctx context.Context, _ json.RawMessage, planned Row, _ Reporter) (Row, error) {
	f.note(ctx, planned.RowID, "replan")
	return f.row(planned.RowID), nil
}

func (f *ownerFixer) note(ctx context.Context, row, stage string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.marked == nil {
		f.marked = map[string]bool{}
	}
	if OwnerApplyFor(ctx, row) {
		f.marked[stage+":"+row] = true
	}
}

func (f *ownerFixer) Apply(ctx context.Context, w *Writer, fresh Row) error {
	f.note(ctx, fresh.RowID, "apply")
	_, err := w.Modify(fresh.RowID, func(b *database.Book) error {
		b.Title += " (done)"
		return nil
	})
	return err
}

// ownerWho is the apply run every grant in these tests is minted for: the
// op's actor is the granting user and owner_email is the grant's email.
var ownerWho = OwnerRedeemer{ActorUserID: "owner", IsOwner: func(e string) bool { return e == "owner@example.test" }}

func grantFor(t *testing.T, g *OwnerGrants, rows ...string) string {
	t.Helper()
	tok, err := g.Issue(OwnerGrant{UserID: "owner", AuthMethod: "cf_access", AccessEmail: "owner@example.test", FixerID: "owner-fx", PlanOpID: "op-plan", RowIDs: rows})
	require.NoError(t, err)
	return tok
}

func TestRunPlan_CountsAndPagesOwnerRows(t *testing.T) {
	s := newMemStore()
	for _, id := range []string{"own", "manual", "fix"} {
		s.add(id, id, "/lib/A/"+id+"/x.m4b", nil)
	}
	plan := planFor(t, s, &ownerFixer{s: s})
	require.Equal(t, 1, plan.OwnerApplicable)
	page, err := plan.Page("op-plan", FilterOwnerApplicable, "", 0, 10)
	require.NoError(t, err)
	require.Len(t, page.Rows, 1)
	require.Equal(t, "own", page.Rows[0].RowID)
	require.Equal(t, 1, page.OwnerApplicable)
}

// A guard the fixer cannot see (here a Doctor Who path) withdraws the owner's
// Apply at plan time; the row stays skipped as the fixer said.
func TestRunPlan_GuardWithdrawsOwnerApply(t *testing.T) {
	s := newMemStore()
	s.add("own", "own", "/lib/Doctor Who/own/x.m4b", nil)
	s.add("manual", "manual", "/lib/A/manual/x.m4b", nil)
	s.add("fix", "fix", "/lib/A/fix/x.m4b", nil)
	plan := planFor(t, s, &ownerFixer{s: s})
	require.Zero(t, plan.OwnerApplicable)
	for _, r := range plan.Rows {
		if r.RowID == "own" {
			require.False(t, r.OwnerApplicable)
			require.Equal(t, SkipITunes, r.Skipped)
			require.Contains(t, r.SkipReason, "not owner-applicable")
			require.NotEmpty(t, r.Holds, "the guard's hold is listed")
			last := r.Holds[len(r.Holds)-1]
			require.NotEmpty(t, last.Kind)
			require.Contains(t, r.SkipReason, last.Why)
			require.False(t, last.OwnerOK, "a guard hold is never the owner's to resolve")
		}
	}
}

// 2026-10-07 review: a grant token is a bearer value in op params, and any
// caller who can read an operation could copy it into an op of its own (or
// redeem it after owner_email changed). It now redeems only for an op
// enqueued for the user it was minted for, while its Access email is still
// the configured owner.
func TestResolveOwnerApproval_BoundToRedeemer(t *testing.T) {
	notOwner := func(string) bool { return false }
	for name, who := range map[string]OwnerRedeemer{
		"op enqueued for another user": {ActorUserID: "someone-else", IsOwner: ownerWho.IsOwner},
		"op with no actor":             {IsOwner: ownerWho.IsOwner},
		"owner_email changed since":    {ActorUserID: "owner", IsOwner: notOwner},
		"no owner check":               {ActorUserID: "owner"},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewOwnerGrants()
			p := ApplyParams{FixerID: "owner-fx", PlanOpID: "op-plan", OwnerApplyRowIDs: []string{"own"}, OwnerGrant: grantFor(t, g, "own")}
			a := ResolveOwnerApproval(g, p, who)
			require.NotNil(t, a)
			require.NotEmpty(t, a.Refused)
			// Refused or not, the grant is consumed: the rightful run that
			// races in after a copied token finds nothing either.
			require.NotEmpty(t, ResolveOwnerApproval(g, p, ownerWho).Refused)
		})
	}
	g := NewOwnerGrants()
	p := ApplyParams{FixerID: "owner-fx", PlanOpID: "op-plan", OwnerApplyRowIDs: []string{"own"}, OwnerGrant: grantFor(t, g, "own")}
	require.Empty(t, ResolveOwnerApproval(g, p, ownerWho).Refused, "the run enqueued for the owner")
}

// An owner grant is minted only for a verified Cloudflare Access owner
// sign-in (owner decision 2026-10-07), whoever calls Issue: a session, an
// API key or an Access grant with no email is refused, so the exceptions a
// grant unlocks (the owner row and its OwnerITunesDatabaseOnly books) cannot
// be reached any other way.
func TestOwnerGrants_IssueOnlyForAccessOwner(t *testing.T) {
	g := NewOwnerGrants()
	base := OwnerGrant{UserID: "owner", FixerID: "fx", PlanOpID: "op", RowIDs: []string{"own"}}
	for name, mut := range map[string]func(*OwnerGrant){
		"password session": func(gr *OwnerGrant) { gr.AuthMethod = "session"; gr.AccessEmail = "owner@example.test" },
		"api key":          func(gr *OwnerGrant) { gr.AuthMethod = "api_key"; gr.AccessEmail = "owner@example.test" },
		"access, no email": func(gr *OwnerGrant) { gr.AuthMethod = OwnerAuthMethod },
		"no method":        func(gr *OwnerGrant) { gr.AccessEmail = "owner@example.test" },
	} {
		gr := base
		mut(&gr)
		if _, err := g.Issue(gr); err == nil {
			t.Errorf("%s: Issue minted a grant", name)
		}
	}
	gr := base
	gr.AuthMethod, gr.AccessEmail = OwnerAuthMethod, "owner@example.test"
	if _, err := g.Issue(gr); err != nil {
		t.Fatalf("access owner grant refused: %v", err)
	}
}

// Writes implements Fixer: Modify, and the owner audit note the engine
// journals for an owner row (journalOwnerApply: operations).
func (f *ownerFixer) Writes() []bookres.Resource { return []bookres.Resource{bookres.Operations} }
