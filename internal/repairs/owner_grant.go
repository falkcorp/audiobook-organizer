// file: internal/repairs/owner_grant.go
// guid: 318ffa09-b75c-4f60-a318-4fe9851b94db

package repairs

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
)

// OutcomeOwnerRefused: an owner row was asked for without a valid owner grant,
// or the re-plan no longer offers it to the owner.
const OutcomeOwnerRefused = "owner_apply_refused"

// ownerGrantTTL is how long a grant waits for its apply run to start. An apply
// queues behind at most the one running apply (ApplyConcurrencyKey) and its
// scan stand-down, so a grant that outlives this is stale.
const ownerGrantTTL = 2 * time.Hour

// ownerBindWait is how long a run waits for the grant of its plan to be bound:
// core can start the apply run before the approval that created it has
// answered the handler, which binds the grant right after.
const ownerBindWait = 30 * time.Second

// ErrOwnerGrantPending: the plan already has an owner grant (a second click on
// the same trial while the first is being started).
var ErrOwnerGrantPending = errors.New("an owner apply of this trial was already started")

// OwnerGrant is one owner approval: who approved which row of which plan.
type OwnerGrant struct {
	UserID string
	// OwnerEmail is the owner_email the request's verified Cloudflare Access
	// sign-in was proven to be. Only a caller that made that proof may mint.
	OwnerEmail string
	FixerID    string
	PlanRun    string
	RowID      string
}

// OwnerGrants holds the owner approvals minted by this process, one per plan
// run (core approves a plan once, so a plan has one apply run). In memory on
// purpose: a run's params, its plan and its approval are all things another
// caller can write or start, so none of them says "the owner clicked this".
// A restart drops every grant, and a grant is gone once redeemed, so a resumed
// or retried apply never applies an owner row.
type OwnerGrants struct {
	ownerEmail func() string
	now        func() time.Time
	bindWait   time.Duration

	mu sync.Mutex
	m  map[string]*PendingOwnerGrant // by plan run
}

// NewOwnerGrants returns an empty store. ownerEmail is the owner_email
// configured now, read when a grant is minted and again when it is redeemed.
func NewOwnerGrants(ownerEmail func() string) *OwnerGrants {
	return &OwnerGrants{ownerEmail: ownerEmail, now: time.Now, bindWait: ownerBindWait, m: map[string]*PendingOwnerGrant{}}
}

// PendingOwnerGrant is a minted grant no run has redeemed. Its minter must
// Bind it to the apply run it was minted for, or Revoke it.
type PendingOwnerGrant struct {
	store   *OwnerGrants
	grant   OwnerGrant
	expires time.Time
	// bound is closed once run is set; run is written before the close.
	bound chan struct{}
	run   tasks.RunID
}

// Issue mints the grant g. ErrOwnerGrantPending when its plan has one.
func (s *OwnerGrants) Issue(g OwnerGrant) (*PendingOwnerGrant, error) {
	if s == nil {
		return nil, errors.New("repairs: no owner grant store")
	}
	if g.UserID == "" || g.FixerID == "" || g.PlanRun == "" || g.RowID == "" {
		return nil, errors.New("repairs: an owner grant needs a user, fixer, plan and row")
	}
	if !s.isOwner(g.OwnerEmail) {
		return nil, errors.New("repairs: an owner grant is minted only for the configured owner_email")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for k, p := range s.m {
		if now.After(p.expires) {
			delete(s.m, k)
		}
	}
	if s.m[g.PlanRun] != nil {
		return nil, ErrOwnerGrantPending
	}
	p := &PendingOwnerGrant{store: s, grant: g, expires: now.Add(ownerGrantTTL), bound: make(chan struct{})}
	s.m[g.PlanRun] = p
	return p, nil
}

func (s *OwnerGrants) isOwner(email string) bool {
	return s.ownerEmail != nil && auth.IsOwnerEmail(email, s.ownerEmail())
}

// Bind names the one run that may redeem the grant. Call it once.
func (p *PendingOwnerGrant) Bind(run tasks.RunID) {
	p.run = run
	close(p.bound)
}

// Revoke drops the grant (the approval it was minted for did not happen).
func (p *PendingOwnerGrant) Revoke() { p.store.drop(p) }

// drop removes p and reports whether it was still there.
func (s *OwnerGrants) drop(p *PendingOwnerGrant) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m[p.grant.PlanRun] != p {
		return false
	}
	delete(s.m, p.grant.PlanRun)
	return true
}

// OwnerRedeemer is the apply run asking for its owner grant.
type OwnerRedeemer struct {
	Run         tasks.RunID
	PlanRun     string
	FixerID     string
	ActorUserID string
}

// Redeem consumes the grant of who's plan and returns it. A nil grant means the
// run applies no owner row; why then says what was wrong with a grant that was
// there, and is "" when there was none (every ordinary apply).
func (s *OwnerGrants) Redeem(ctx context.Context, who OwnerRedeemer) (g *OwnerGrant, why string) {
	if s == nil || who.PlanRun == "" {
		return nil, ""
	}
	s.mu.Lock()
	p := s.m[who.PlanRun]
	s.mu.Unlock()
	if p == nil {
		return nil, ""
	}
	wait := time.NewTimer(s.bindWait)
	defer wait.Stop()
	select {
	case <-p.bound:
	case <-ctx.Done():
		s.drop(p)
		return nil, "the run was stopped before its owner grant was ready"
	case <-wait.C:
		s.drop(p)
		return nil, "the owner grant was never bound to a run"
	}
	if who.Run == "" || p.run != who.Run {
		// Left in place: another run must not be able to burn the owner's click.
		return nil, "the owner grant is for another run"
	}
	if !s.drop(p) {
		return nil, "the owner grant was already used"
	}
	switch {
	case s.now().After(p.expires):
		return nil, "the owner grant expired"
	case p.grant.FixerID != who.FixerID:
		return nil, "the owner grant is for another fixer"
	case who.ActorUserID == "" || p.grant.UserID != who.ActorUserID:
		return nil, "the owner grant was minted for another user than the one this apply runs for"
	case !s.isOwner(p.grant.OwnerEmail):
		return nil, "the owner grant's sign-in is not the configured owner_email any more"
	}
	return &p.grant, ""
}

// ownerApplyNote is the NewValue of an owner apply's audit note
// (undo.ChangeTypeRepairOwnerApply).
type ownerApplyNote struct {
	UserID     string `json:"user_id"`
	AuthMethod string `json:"auth_method"`
	FixerID    string `json:"fixer_id"`
	RowID      string `json:"row_id"`
	Reason     string `json:"reason,omitempty"`
}

// journalOwnerApply journals who applied the owner-only row, on every book the
// owner apply writes (Row.OwnerWrites; every book of the row when the fixer
// named none).
func journalOwnerApply(w *Writer, g *OwnerGrant, row Row) error {
	v, err := json.Marshal(ownerApplyNote{UserID: g.UserID, AuthMethod: string(auth.MethodCFAccess),
		FixerID: g.FixerID, RowID: row.RowID, Reason: row.OwnerApplyReason})
	if err != nil {
		return err
	}
	books := row.OwnerWrites
	if len(books) == 0 {
		books = row.BookIDs
	}
	if err := CheckBooks(w, books...); err != nil {
		return err
	}
	for _, id := range books {
		if err := w.Journal(id, undo.ChangeTypeRepairOwnerApply, "row:"+row.RowID, "", string(v)); err != nil {
			return err
		}
	}
	return nil
}
