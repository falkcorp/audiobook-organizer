// file: internal/server/guest_service_tokens.go
// version: 1.2.2
// guid: 9e4b7c15-2a83-4d60-b1f9-6c8d0a3e5f72
// last-edited: 2026-11-09

package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/activity"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/cfaccesspolicy"
	"github.com/falkcorp/audiobook-organizer/internal/cfservicetoken"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/httputil"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
	servermiddleware "github.com/falkcorp/audiobook-organizer/internal/server/middleware"
	"github.com/gin-gonic/gin"
)

// Per-guest Cloudflare service tokens (owner decision 2026-10-22).
//
// A guest who uses the Audiobookshelf-compatible phone app cannot do
// Cloudflare's browser login, so accepting an emailed invitation (from an
// active admin, the same gate as the guest-policy sync) mints that guest's OWN
// service token, adds that ONE token id to the non-identity "books" policy
// (CF_SERVICE_AUTH_POLICY_ID; never any_valid_service_token), and returns the
// client id and secret in the accept response, once. The server keeps only the
// token id and a SHA-256 of the secret (database.GuestServiceToken).
//
// Off by default (CF_GUEST_SERVICE_TOKENS). It fails closed: when Cloudflare
// answers 403 (the API token lacks "Access: Service Tokens Edit") nothing is
// minted, the accept still succeeds, the guest is told to ask the admin, and
// the admin sees the exact reason on the Users page.
//
// Ordering and races. The record is written (pending) BEFORE Cloudflare is
// called, then moves pending -> minted (token id recorded) -> active (in the
// policy). Every move is an UpdateGuestServiceToken under the store lock that
// checks the status it expects, and the revoke sets "revoking" under that same
// lock before touching Cloudflare, so exactly one side sees the other:
//   - a revoke that lands mid-mint makes the mint's next move fail its status
//     check, and the mint deletes the token it just made;
//   - a revoke that landed before the record existed is caught by re-reading
//     the user after the pending record is written: a deactivation locks the
//     user first and revokes second, so either the lock is visible or the
//     record is.
// The revoke always tries the policy-rule removal when a token id is recorded
// (idempotent, a read when nothing is there), so it does not depend on the
// PolicyAdded flag having won a race.
//
// Issuing a key from the admin panel (guest_key_reissue.go) reuses all of the
// above through the same mint core (mintGuestTokenCore) and adds three rules:
//   - revoke first, then mint, never the other way round. The record holds one
//     token id, and reapOrphanedMint deletes EVERY token named aorg-guest-<id>
//     on the assumption that the pending record makes this the only mint for
//     that guest; two live same-named tokens would break that;
//   - the old record is REOPENED (revoked -> pending) by a status-checked
//     update, so there is still exactly one record per guest and the keyspace
//     does not change;
//   - the revoke refuses an in-flight record (pending, minted, revoking) when a
//     reissue asks for it: revokeGuestServiceToken is built to kill a mint in
//     flight, and a double click must not destroy the first reissue's key.

// guestTokenTimeout bounds one mint or revoke (token call plus policy edit).
const guestTokenTimeout = 45 * time.Second

// guestTokenListTimeout bounds the read-only last-seen lookup behind the admin
// list, which must not make the panel hang when Cloudflare is slow.
const guestTokenListTimeout = 10 * time.Second

// Admin-facing wording. None of it goes to the guest.
const (
	guestTokenForbiddenMsg = "Cloudflare refused (HTTP 403): the server's API token (CF_POLICY_API_TOKEN) is missing the " +
		"Account > Access: Service Tokens > Edit permission. Add it, then use Reissue on this guest's row. " +
		"This guest's account works in a browser"
	// guestTokenUnavailableMsg is all the guest is told when a mint fails.
	guestTokenUnavailableMsg = "Phone app access could not be set up automatically. Your account works in a browser; ask the person who invited you about the phone app."
)

// Audit entry types (activity tier "audit"). None carries a secret, a client id
// or an email address.
const (
	auditGuestTokenMinted       = activity.TypeGuestServiceTokenPrefix + "minted"
	auditGuestTokenMintFailed   = activity.TypeGuestServiceTokenPrefix + "mint_failed"
	auditGuestTokenRevoked      = activity.TypeGuestServiceTokenPrefix + "revoked"
	auditGuestTokenRevokeFailed = activity.TypeGuestServiceTokenPrefix + "revoke_failed"
	// Admin-issued keys (guest_key_reissue.go): a key was issued by email, or
	// the issue failed after a key was made and that key was revoked again.
	// "Reissued" covers a first key as well as a replacement; the details say which.
	auditGuestTokenReissued      = activity.TypeGuestServiceTokenPrefix + "reissued"
	auditGuestTokenReissueFailed = activity.TypeGuestServiceTokenPrefix + "reissue_failed"
)

// guestTokenCloudflare is the slice of *cfservicetoken.Client the feature uses.
type guestTokenCloudflare interface {
	Create(ctx context.Context, name string) (*cfservicetoken.Created, error)
	Revoke(ctx context.Context, id string) (bool, error)
	List(ctx context.Context) ([]cfservicetoken.Token, error)
}

// guestTokenPolicy is the slice of *cfaccesspolicy.Client for the books policy.
type guestTokenPolicy interface {
	EnsureServiceToken(ctx context.Context, tokenID string) (cfaccesspolicy.Result, error)
	RemoveServiceToken(ctx context.Context, tokenID string) (cfaccesspolicy.Result, error)
	PlanServiceToken(ctx context.Context, tokenID string) ([]byte, cfaccesspolicy.Result, error)
}

// guestTokenState holds the two shared clients, built once (the settings are
// environment-only and fixed for the life of the process). The books-policy
// client is its own instance with its own mutex, separate from the guest-email
// policy client. The overrides, set before first use, replace them (tests).
type guestTokenState struct {
	once           sync.Once
	api            guestTokenCloudflare
	policy         guestTokenPolicy
	err            error
	apiOverride    guestTokenCloudflare
	policyOverride guestTokenPolicy

	// reissueGuard holds the user ids with an admin key issue in flight (see
	// guest_key_reissue.go). reissueWait overrides how long the handler waits
	// for one before answering 202 (tests); zero means the default.
	reissueGuard sync.Map
	reissueWait  time.Duration
}

// guestTokenClients returns the clients, or an error when the settings are
// missing or invalid. They are built from the Cloudflare settings alone, not
// the feature flag, so an admin can still revoke tokens after the flag is
// switched off.
func (s *Server) guestTokenClients() (guestTokenCloudflare, guestTokenPolicy, error) {
	st := &s.guestTokens
	st.once.Do(func() {
		if st.apiOverride != nil && st.policyOverride != nil {
			st.api, st.policy = st.apiOverride, st.policyOverride
			return
		}
		snap := config.Snapshot()
		if snap.CFAccountID == "" || snap.CFPolicyAPIToken == "" || snap.CFServiceAuthPolicyID == "" {
			st.err = errors.New("CF_ACCOUNT_ID, CF_POLICY_API_TOKEN and CF_SERVICE_AUTH_POLICY_ID must all be set")
			return
		}
		if snap.GuestServiceTokensPolicyClash() {
			st.err = errors.New("CF_SERVICE_AUTH_POLICY_ID must not be the guest email policy (CF_GUESTS_POLICY_ID)")
			return
		}
		api, err := cfservicetoken.New(cfservicetoken.Config{
			AccountID: snap.CFAccountID, APIToken: snap.CFPolicyAPIToken, HTTPClient: s.cloudflareHTTP,
		})
		if err != nil {
			st.err = err
			return
		}
		pol, err := cfaccesspolicy.New(cfaccesspolicy.Config{
			AccountID: snap.CFAccountID, PolicyID: snap.CFServiceAuthPolicyID, APIToken: snap.CFPolicyAPIToken,
			HTTPClient: s.cloudflareHTTP,
		})
		if err != nil {
			st.err = err
			return
		}
		st.api, st.policy = api, pol
	})
	return st.api, st.policy, st.err
}

// warnGuestServiceTokensMisconfigured logs, at startup, the flag being on
// without the settings it needs.
func warnGuestServiceTokensMisconfigured(snap config.Config) {
	if snap.CFGuestServiceTokens && snap.GuestServiceTokensPolicyClash() {
		inviteAccessLog.Warn("CF_GUEST_SERVICE_TOKENS is on but CF_SERVICE_AUTH_POLICY_ID is the same policy as CF_GUESTS_POLICY_ID: " +
			"the books policy must be a different, non-identity policy; no phone-app tokens will be minted")
	} else if snap.GuestServiceTokensMisconfigured() {
		inviteAccessLog.Warn("CF_GUEST_SERVICE_TOKENS is on but CF_ACCOUNT_ID, CF_POLICY_API_TOKEN and CF_SERVICE_AUTH_POLICY_ID " +
			"are not all set: no phone-app tokens will be minted until they are")
	}
}

// guestTokenIssue is what the accept response carries about the phone-app
// key: the credential once, or the fact that none could be made. It is the
// only place the client secret lives after Cloudflare answers, so every fmt
// verb prints it redacted.
type guestTokenIssue struct {
	Issued bool
	// TokenID is the Cloudflare token's id: not a secret.
	TokenID      string
	ClientID     string
	ClientSecret string
	Message      string
}

func (g guestTokenIssue) redacted() string {
	return fmt.Sprintf("guestTokenIssue{Issued:%v ClientSecret:[redacted]}", g.Issued)
}
func (g guestTokenIssue) String() string   { return g.redacted() }
func (g guestTokenIssue) GoString() string { return g.redacted() }
func (g guestTokenIssue) Format(f fmt.State, _ rune) {
	_, _ = f.Write([]byte(g.redacted()))
}

// response is the accept response's phone_app object.
func (g *guestTokenIssue) response() gin.H {
	if g.Issued {
		return gin.H{
			"status": "issued", "client_id": g.ClientID, "client_secret": g.ClientSecret,
			"id_header": "CF-Access-Client-Id", "secret_header": "CF-Access-Client-Secret",
		}
	}
	return gin.H{"status": "unavailable", "message": g.Message}
}

func hashSecret(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// guestTokenErrText turns a Cloudflare failure into the admin-facing detail.
// It is built ONLY from fixed wording, the HTTP status and Cloudflare's numeric
// error codes (all the clients keep). Cloudflare's free text, and the text of
// any transport error, never reaches a log line, an audit entry, a stored
// record, an HTTP response or the admin list: it is data, not ours to repeat.
func guestTokenErrText(step string, err error) string {
	var tokErr *cfservicetoken.APIError
	var polErr *cfaccesspolicy.APIError
	switch {
	case errors.Is(err, cfservicetoken.ErrForbidden), cfaccesspolicy.IsForbidden(err):
		return step + ": " + guestTokenForbiddenMsg
	case errors.Is(err, context.Canceled):
		return step + ": the server shut down before Cloudflare answered"
	case errors.Is(err, context.DeadlineExceeded):
		return step + ": Cloudflare did not answer in time"
	case errors.As(err, &tokErr):
		return step + ": " + statusWording(tokErr.Status, tokErr.Error())
	case errors.As(err, &polErr):
		return step + ": " + statusWording(polErr.Status, polErr.Error())
	case errors.Is(err, cfservicetoken.ErrBadResponse):
		return step + ": Cloudflare's answer was not in the expected form"
	case errors.Is(err, cfaccesspolicy.ErrWriteUnverified):
		return step + ": the books policy may have been changed but Cloudflare did not confirm it"
	}
	return step + ": the request to Cloudflare failed"
}

// statusWording is fixed wording for an HTTP status, followed by the client's
// own rendering of it (status and numeric codes only).
func statusWording(status int, rendered string) string {
	switch {
	case status == http.StatusUnauthorized:
		return "Cloudflare rejected the API token (" + rendered + ")"
	case status == http.StatusNotFound:
		return "Cloudflare could not find it (" + rendered + ")"
	case status == http.StatusTooManyRequests:
		return "Cloudflare is rate limiting this server (" + rendered + ")"
	case status >= 500:
		return "Cloudflare had an error (" + rendered + ")"
	}
	return "Cloudflare refused the request (" + rendered + ")"
}

// ambiguousCreateFailure reports a failed Create that may nonetheless have made
// a token: anything except a definite 4xx refusal from Cloudflare (a 403 is the
// permission problem, a 400 a rejected request: nothing was made).
func ambiguousCreateFailure(err error) bool {
	var ae *cfservicetoken.APIError
	if errors.As(err, &ae) && ae.Status >= 400 && ae.Status < 500 {
		return false
	}
	return !errors.Is(err, cfservicetoken.ErrProtected) && !errors.Is(err, cfservicetoken.ErrInvalidID)
}

// reapOrphanedMint lists Cloudflare's tokens, finds those named exactly name
// (cfservicetoken.Name(userID): one per guest, and the pending record guarantees
// this is the only mint for that guest) and deletes them. It runs on fresh
// bounded contexts because the mint's own may be the thing that expired. It
// returns text to append to the admin-facing detail, empty when nothing needed
// saying, and clean: false when Cloudflare could not be asked or an orphan
// could not be deleted, so a token may still be live.
func (s *Server) reapOrphanedMint(parent context.Context, api guestTokenCloudflare, name string) (note string, clean bool) {
	ctx := context.WithoutCancel(parent)
	list, err := listWithTimeout(ctx, api)
	if err != nil {
		return "; Cloudflare could not be asked whether a token named " + name + " was made: check the dashboard and delete it if it exists (" + guestTokenErrText("listing tokens", err) + ")", false
	}
	var problems []string
	reaped := 0
	for _, t := range list {
		if t.Name != name {
			continue
		}
		rctx, cancel := context.WithTimeout(ctx, guestTokenListTimeout)
		_, rerr := api.Revoke(rctx, t.ID)
		cancel()
		if rerr != nil {
			problems = append(problems, guestTokenErrText("deleting the orphaned token "+t.ID, rerr))
			continue
		}
		reaped++
	}
	switch {
	case len(problems) > 0:
		return "; an orphaned token named " + name + " was found but not deleted, delete it by hand: " + joinProblems(problems), false
	case reaped > 0:
		return fmt.Sprintf("; %d orphaned token(s) named %s were deleted", reaped, name), true
	}
	return "", true
}

// mintGuestServiceToken is called by handleAcceptInvite after the account and
// session exist. It returns nil when the feature does not apply to this accept
// (off, or the invite did not earn an SSO grant), otherwise the issue to put
// in the response. It never fails the accept and never logs the secret.
//
// The accept-only parts live here (the flag, the invite's SSO gate, writing the
// pending record, the opt-in email); the mint itself is mintGuestTokenCore,
// shared with the admin's issue-a-key action.
func (s *Server) mintGuestServiceToken(parent context.Context, inviteToken string, user *database.User) *guestTokenIssue {
	snap := config.Snapshot()
	if !snap.CFGuestServiceTokens {
		return nil
	}
	store := s.storeForWiring()
	inv, err := store.GetInvite(inviteToken)
	if err != nil || inv == nil || inv.SSOGrant != database.InviteSSOGranted {
		return nil // same gate as the guest-policy sync: emailed, active admin created it
	}
	tokens, ok := database.AsCapability[database.GuestServiceTokenStore](store)
	if !ok {
		inviteAccessLog.Warn("guest service token: the store cannot hold token records, none minted")
		return &guestTokenIssue{Message: guestTokenUnavailableMsg}
	}
	if err := tokens.CreateGuestServiceToken(database.GuestServiceToken{
		UserID: user.ID, Name: cfservicetoken.Name(user.ID), Status: database.GuestTokenPending,
	}); err != nil {
		inviteAccessLog.Warn("guest service token: writing the pending record failed, none minted: %v", logger.SanitizeLogValue(err.Error()))
		return &guestTokenIssue{Message: guestTokenUnavailableMsg}
	}
	issue, _ := s.mintGuestTokenCore(parent, s.guestUsers(), tokens, user, "")
	if issue.Issued {
		s.emailGuestToken(user, issue)
	}
	return issue
}

// mintGuestTokenCore mints user's service token once the PENDING record exists:
// the caller wrote it (accept created it, an admin issue created or reopened
// it). It checks the settings, re-reads the user, creates the token at
// Cloudflare (reaping an ambiguous failure), moves pending -> minted -> active
// with the token in the books policy, and writes the minted audit entry. actorID
// is the admin who asked ("" for accept) and only shows in that entry.
//
// It returns the guest-facing issue and, when the mint failed, the admin-facing
// detail (guestTokenUnavailableMsg is written for the guest and says nothing
// useful to an admin). The detail is the same text the record carries for the
// Users page. On success the issue holds the secret, which lives only there.
func (s *Server) mintGuestTokenCore(parent context.Context, users guestKeyUsers, tokens database.GuestServiceTokenStore, user *database.User, actorID string) (issue *guestTokenIssue, adminDetail string) {
	snap := config.Snapshot()
	name := cfservicetoken.Name(user.ID)
	unavailable := func(detail string) (*guestTokenIssue, string) {
		return &guestTokenIssue{Message: guestTokenUnavailableMsg}, detail
	}
	fail := func(detail string) (*guestTokenIssue, string) {
		s.finishGuestTokenFailed(tokens, user.ID, detail)
		return unavailable(detail)
	}
	const lostRaceDetail = "the account's phone-app key was revoked (or the account deactivated) while the new key was being made; the new token was deleted again"

	if !snap.GuestServiceTokensEnabled() {
		return fail("CF_GUEST_SERVICE_TOKENS is on but CF_ACCOUNT_ID, CF_POLICY_API_TOKEN and CF_SERVICE_AUTH_POLICY_ID are not all set, or CF_SERVICE_AUTH_POLICY_ID is the same policy as CF_GUESTS_POLICY_ID")
	}
	api, policy, err := s.guestTokenClients()
	if err != nil {
		return fail("the Cloudflare settings are invalid: " + logger.SanitizeLogValue(err.Error()))
	}
	// A deactivation locks the user BEFORE it looks for a record, so after the
	// pending record exists either the lock is visible here or the revoke sees
	// the record.
	if u, uerr := users.GetUserByID(parent, user.ID); uerr != nil || u == nil || u.Status != "active" {
		return fail("the account was deactivated before the token was made; nothing was minted")
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), guestTokenTimeout)
	defer cancel()
	created, err := api.Create(ctx, name)
	if err != nil {
		if created != nil && created.ID != "" {
			// Cloudflare made a token but its answer was unusable: remove it.
			if _, rerr := api.Revoke(ctx, created.ID); rerr != nil {
				detail := guestTokenErrText("minted token unusable, and removing it failed", rerr)
				s.finishRevokeFailed(tokens, user.ID, created.ID, detail)
				return unavailable(detail)
			}
		}
		detail := guestTokenErrText("creating the service token", err)
		if ambiguousCreateFailure(err) {
			// Cloudflare may have made the token even though we got no usable
			// answer (a timeout, a 5xx, a malformed reply): look for one with
			// our exact name and delete it, so no unrecorded credential lives on.
			note, _ := s.reapOrphanedMint(parent, api, name)
			detail += note
		}
		return fail(detail)
	}

	// cleanup removes the token (and any policy rule) this mint made.
	cleanup := func(why string) (*guestTokenIssue, string) {
		var problems []string
		if _, rerr := api.Revoke(ctx, created.ID); rerr != nil {
			problems = append(problems, guestTokenErrText("deleting the token", rerr))
		}
		if _, rerr := policy.RemoveServiceToken(ctx, created.ID); rerr != nil && !errors.Is(rerr, cfaccesspolicy.ErrProtectedToken) {
			problems = append(problems, guestTokenErrText("removing the policy rule", rerr))
		}
		if len(problems) > 0 {
			detail := why + "; cleanup incomplete: " + joinProblems(problems)
			s.finishRevokeFailed(tokens, user.ID, created.ID, detail)
			return unavailable(detail)
		}
		return fail(why)
	}

	if _, err := tokens.UpdateGuestServiceToken(user.ID, func(g *database.GuestServiceToken) error {
		if g.Status != database.GuestTokenPending {
			return errGuestTokenLostRace
		}
		g.TokenID, g.SecretHash, g.Status = created.ID, hashSecret(created.ClientSecret), database.GuestTokenMinted
		return nil
	}); err != nil {
		if errors.Is(err, errGuestTokenLostRace) || errors.Is(err, database.ErrGuestServiceTokenNotFound) {
			// Revoked while Cloudflare was answering: delete what was just made.
			s.cleanupLostMint(ctx, api, policy, user.ID, created.ID)
			return unavailable(lostRaceDetail)
		}
		return cleanup("recording the minted token failed: " + logger.SanitizeLogValue(err.Error()))
	}

	_, err = policy.EnsureServiceToken(ctx, created.ID)
	unverified := errors.Is(err, cfaccesspolicy.ErrWriteUnverified)
	if err != nil && !unverified {
		return cleanup(guestTokenErrText("adding the token to the books policy", err))
	}
	note := ""
	if unverified {
		note = "added, but Cloudflare's answer could not confirm it; check the books policy"
	}
	if _, err := tokens.UpdateGuestServiceToken(user.ID, func(g *database.GuestServiceToken) error {
		if g.Status != database.GuestTokenMinted {
			return errGuestTokenLostRace
		}
		g.Status, g.PolicyAdded, g.Detail = database.GuestTokenActive, true, note
		return nil
	}); err != nil {
		if errors.Is(err, errGuestTokenLostRace) {
			s.cleanupLostMint(ctx, api, policy, user.ID, created.ID)
			return unavailable(lostRaceDetail)
		}
		return cleanup("recording the active token failed: " + logger.SanitizeLogValue(err.Error()))
	}

	inviteAccessLog.Info("guest service token: minted and added to the books policy for account %s (token %s)", user.ID, created.ID)
	mintedDetail := ""
	if actorID != "" {
		mintedDetail = "by admin account " + actorID
	}
	s.recordGuestTokenAudit(auditGuestTokenMinted, "info", user.ID, created.ID, mintedDetail, "a per-guest Cloudflare service token was minted and added to the books policy")
	return &guestTokenIssue{Issued: true, TokenID: created.ID, ClientID: created.ClientID, ClientSecret: created.ClientSecret}, ""
}

var errGuestTokenLostRace = errors.New("the record was revoked while the token was being made")

func joinProblems(p []string) string {
	var out strings.Builder
	for i, x := range p {
		if i > 0 {
			out.WriteString("; ")
		}
		out.WriteString(x)
	}
	return out.String()
}

// cleanupLostMint removes a token whose mint lost a race with a revoke, and
// marks the record revoked when that succeeds.
func (s *Server) cleanupLostMint(ctx context.Context, api guestTokenCloudflare, policy guestTokenPolicy, userID, tokenID string) {
	_, aerr := api.Revoke(ctx, tokenID)
	_, perr := policy.RemoveServiceToken(ctx, tokenID)
	if aerr != nil || perr != nil {
		err := aerr
		if err == nil {
			err = perr
		}
		// The record may already say "revoked" (that revoke saw no token yet);
		// a token is still out there, so say so where the admin looks.
		if tokens, ok := database.AsCapability[database.GuestServiceTokenStore](s.storeForWiring()); ok {
			s.finishRevokeFailed(tokens, userID, tokenID, "revoked during the mint, and removing the new token failed: "+guestTokenErrText("cleanup", err))
		}
		return
	}
	inviteAccessLog.Info("guest service token: account %s was revoked during the mint; token %s removed again", userID, tokenID)
}

// finishGuestTokenFailed records a mint that failed with nothing left behind.
func (s *Server) finishGuestTokenFailed(tokens database.GuestServiceTokenStore, userID, detail string) {
	if _, err := tokens.UpdateGuestServiceToken(userID, func(g *database.GuestServiceToken) error {
		if g.Status == database.GuestTokenRevoked || g.Status == database.GuestTokenRevoking {
			return errGuestTokenLostRace // a revoke already settled it; keep that
		}
		g.Status, g.Detail = database.GuestTokenFailed, detail
		return nil
	}); err != nil && !errors.Is(err, errGuestTokenLostRace) {
		inviteAccessLog.Warn("guest service token: recording the failed mint failed: %v", logger.SanitizeLogValue(err.Error()))
	}
	inviteAccessLog.Warn("guest service token: not minted for account %s: %s", userID, logger.SanitizeLogValue(detail))
	s.recordGuestTokenAudit(auditGuestTokenMintFailed, "warn", userID, "", detail, "a per-guest Cloudflare service token could not be minted")
}

// finishRevokeFailed records a token that exists at Cloudflare (or may) and
// could not be removed, so the admin can retry the revoke.
func (s *Server) finishRevokeFailed(tokens database.GuestServiceTokenStore, userID, tokenID, detail string) {
	if _, err := tokens.UpdateGuestServiceToken(userID, func(g *database.GuestServiceToken) error {
		if g.TokenID == "" {
			g.TokenID = tokenID
		}
		g.Status, g.Detail = database.GuestTokenRevokeFailed, detail
		return nil
	}); err != nil {
		inviteAccessLog.Warn("guest service token: recording the failed cleanup failed: %v", logger.SanitizeLogValue(err.Error()))
	}
	inviteAccessLog.Warn("guest service token: account %s: token %s may still exist, remove it by hand: %s", userID, tokenID, logger.SanitizeLogValue(detail))
	s.recordGuestTokenAudit(auditGuestTokenRevokeFailed, "warn", userID, tokenID, detail, "a per-guest Cloudflare service token may still exist")
}

// errGuestTokenNone: the user has no token record.
var errGuestTokenNone = errors.New("no phone-app token record for this user")

// revokeGuestServiceToken revokes userID's token: it marks the record
// "revoking" (so a mint in flight sees it), deletes the token at Cloudflare
// (the credential dies first), then removes the policy rule. reason is a short
// label for the audit entry; actorID is the admin who asked, "" for the
// automatic revoke on deactivation. A record with no Cloudflare token behind it
// is simply closed. A second call on a revoked record is a no-op.
func (s *Server) revokeGuestServiceToken(parent context.Context, userID, reason, actorID string) error {
	return s.revokeGuestServiceTokenOpts(parent, userID, reason, actorID, false)
}

// errGuestTokenBusy: a key is being set up or revoked right now (the record is
// pending, minted or revoking) and the caller asked not to disturb it.
var errGuestTokenBusy = errors.New("a phone-app key is being set up or revoked right now")

// beginGuestTokenRevoke is the locked first half of a revoke: it marks the
// record "revoking" and returns what the record held. alreadyRevoked is true
// when it was revoked already (nothing is written). With refuseInFlight a
// record that is pending, minted or revoking is refused with errGuestTokenBusy
// and left untouched: the ordinary revoke is built to kill a mint in flight,
// but an admin reissue must never destroy the key another reissue is making. A
// revoking record is refused only then: the deactivation and the Revoke button
// pass false, so one stuck in revoking stays retryable.
func beginGuestTokenRevoke(tokens database.GuestServiceTokenStore, userID string, refuseInFlight bool) (snapshot database.GuestServiceToken, alreadyRevoked bool, err error) {
	_, err = tokens.UpdateGuestServiceToken(userID, func(g *database.GuestServiceToken) error {
		snapshot = *g
		if g.Status == database.GuestTokenRevoked {
			alreadyRevoked = true
			return errGuestTokenLostRace // no write
		}
		if refuseInFlight && guestTokenInFlight(g.Status) {
			return errGuestTokenBusy
		}
		g.Status, g.Detail = database.GuestTokenRevoking, ""
		return nil
	})
	if alreadyRevoked {
		return snapshot, true, nil
	}
	return snapshot, false, err
}

// guestTokenInFlight reports a status in which a mint or a revoke is running.
func guestTokenInFlight(status string) bool {
	return status == database.GuestTokenPending || status == database.GuestTokenMinted || status == database.GuestTokenRevoking
}

// revokeGuestServiceTokenOpts is revokeGuestServiceToken with refuseInFlight
// (see beginGuestTokenRevoke).
func (s *Server) revokeGuestServiceTokenOpts(parent context.Context, userID, reason, actorID string, refuseInFlight bool) error {
	tokens, ok := database.AsCapability[database.GuestServiceTokenStore](s.storeForWiring())
	if !ok {
		return errGuestTokenNone
	}
	snapshot, alreadyRevoked, err := beginGuestTokenRevoke(tokens, userID, refuseInFlight)
	if alreadyRevoked {
		return nil
	}
	if err != nil {
		if errors.Is(err, database.ErrGuestServiceTokenNotFound) {
			return errGuestTokenNone
		}
		return err
	}

	closeRecord := func() {
		now := time.Now().UTC()
		if _, err := tokens.UpdateGuestServiceToken(userID, func(g *database.GuestServiceToken) error {
			g.Status, g.Detail, g.PolicyAdded, g.RevokedAt, g.RevokeReason = database.GuestTokenRevoked, "", false, &now, reason
			return nil
		}); err != nil {
			inviteAccessLog.Warn("guest service token: recording the revoke failed: %v", logger.SanitizeLogValue(err.Error()))
		}
	}
	fail := func(detail string) error {
		_, _ = tokens.UpdateGuestServiceToken(userID, func(g *database.GuestServiceToken) error {
			g.Status, g.Detail = database.GuestTokenRevokeFailed, detail
			return nil
		})
		inviteAccessLog.Warn("guest service token: revoking account %s token %s failed: %s", userID, snapshot.TokenID, logger.SanitizeLogValue(detail))
		s.recordGuestTokenAudit(auditGuestTokenRevokeFailed, "warn", userID, snapshot.TokenID, detail, "revoking a guest's Cloudflare service token failed")
		return errors.New(detail)
	}
	if snapshot.TokenID == "" {
		// No token id is recorded. A mint in flight sees "revoking" and deletes
		// its own token, but a pending or revoking record may also be what a
		// crash left AFTER Cloudflare's Create succeeded and BEFORE the id was
		// written: that token is live and nobody holds it. Revoke already means
		// "kill any mint in flight", so reap by name, exactly as a failed mint
		// does (reapOrphanedMint). A failed record has nothing to look for: its
		// mint either reaped its own orphan or Cloudflare refused it.
		if guestTokenInFlight(snapshot.Status) {
			api, _, err := s.guestTokenClients()
			if err != nil {
				return fail("the Cloudflare settings are missing or invalid, so a token left by an interrupted mint could not be looked for; look for one named " + cfservicetoken.Name(userID) + " in the Cloudflare dashboard: " + logger.SanitizeLogValue(err.Error()))
			}
			note, clean := s.reapOrphanedMint(parent, api, cfservicetoken.Name(userID))
			if !clean {
				return fail("no token id was recorded" + note)
			}
			if note != "" {
				reason += note
			}
		}
		closeRecord()
		s.recordGuestTokenAudit(auditGuestTokenRevoked, "info", userID, "", reason, "a guest's phone-app token record was closed (no Cloudflare token was recorded)")
		return nil
	}
	api, policy, err := s.guestTokenClients()
	if err != nil {
		return fail("the Cloudflare settings are missing or invalid, so the token was not deleted; delete " + snapshot.Name + " in the Cloudflare dashboard by hand: " + logger.SanitizeLogValue(err.Error()))
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), guestTokenTimeout)
	defer cancel()
	if _, err := api.Revoke(ctx, snapshot.TokenID); err != nil {
		return fail(guestTokenErrText("deleting the token", err))
	}
	if _, err := policy.RemoveServiceToken(ctx, snapshot.TokenID); err != nil {
		return fail("the token is deleted but its rule is still in the books policy (it admits nothing; remove it by hand): " + guestTokenErrText("removing the policy rule", err))
	}
	closeRecord()
	inviteAccessLog.Info("guest service token: revoked token %s for account %s (%s)", snapshot.TokenID, userID, reason)
	details := reason
	if actorID != "" {
		details += " (by admin account " + actorID + ")"
	}
	s.recordGuestTokenAudit(auditGuestTokenRevoked, "info", userID, snapshot.TokenID, details, "a guest's Cloudflare service token was revoked")
	return nil
}

// RevokeGuestKeyForAccount is the deactivation hook (handlers.GuestTokenRevoker):
// best-effort, in the background, a no-op for a user with no token record.
func (s *Server) RevokeGuestKeyForAccount(userID, reason string) {
	// A deactivated account's unclaimed phone-app key entitlement goes with it.
	s.guestKeyClaims.forget(userID)
	if tokens, ok := database.AsCapability[database.GuestServiceTokenStore](s.storeForWiring()); ok {
		if g, err := tokens.GetGuestServiceToken(userID); err == nil && g == nil {
			// No record yet: a mint in flight is caught by its own user re-read.
			return
		}
	}
	parent := s.bgCtx
	if parent == nil {
		parent = context.Background()
	}
	s.bgWG.Go("guest-service-token-revoke", func() {
		if err := s.revokeGuestServiceToken(parent, userID, reason, ""); err != nil && !errors.Is(err, errGuestTokenNone) {
			inviteAccessLog.Warn("guest service token revoke (%s) did not finish: %v", reason, logger.SanitizeLogValue(err.Error()))
		}
	})
}

// recordGuestTokenAudit writes an audit-tier activity entry. It carries account
// and token ids only: never a secret, a client id or an address.
func (s *Server) recordGuestTokenAudit(typ, level, userID, tokenID, detail, summary string) {
	s.recordGuestTokenAuditWith(typ, level, userID, tokenID, detail, summary, nil)
}

// recordGuestTokenAuditWith is recordGuestTokenAudit plus extra details: only
// non-secret ids and flags (previous_token_id, first_key). The callers pass
// nothing else, and a value must never be a secret, a client id or an address.
func (s *Server) recordGuestTokenAuditWith(typ, level, userID, tokenID, detail, summary string, extra map[string]any) {
	if s.activityService == nil {
		return
	}
	d := map[string]any{"user_id": userID}
	maps.Copy(d, extra)
	if tokenID != "" {
		d["token_id"] = tokenID
	}
	if detail != "" {
		d["detail"] = logger.SanitizeLogValue(detail)
	}
	if err := s.activityService.Record(database.ActivityEntry{
		Timestamp: time.Now().UTC(), Tier: "audit", Type: typ, Level: level, Source: "invite",
		Summary: fmt.Sprintf("%s (account %s)", summary, userID), Details: d,
	}); err != nil {
		inviteAccessLog.Warn("recording the %s audit entry failed: %v", typ, err)
	}
}

// emailGuestToken sends the credential to the account's email address when the
// owner turned INVITE_EMAIL_SERVICE_TOKEN on. Off by default: an email is a
// weaker place for a secret than the one-time page. Background, so a slow relay
// never delays the accept; the secret stays in memory only. The body is the
// same one the admin's issue-a-key action sends (handlers.RenderPhoneKeyEmail).
func (s *Server) emailGuestToken(user *database.User, issue *guestTokenIssue) {
	snap := config.Snapshot()
	if !snap.InviteEmailServiceToken || user.Email == "" {
		return
	}
	sender := s.inviteMailSender()
	if sender == nil {
		return
	}
	msg, err := handlers.RenderPhoneKeyEmail(handlers.PhoneKeyEmail{
		Username: user.Username, ServerURL: snap.InviteBaseURL(s.externalURL),
		ClientID: issue.ClientID, ClientSecret: issue.ClientSecret,
	})
	if err != nil {
		inviteAccessLog.Warn("guest service token email: building the message failed for account %s: %v", user.ID, logger.SanitizeLogValue(err.Error()))
		return
	}
	msg.To = user.Email
	parent := s.bgCtx
	if parent == nil {
		parent = context.Background()
	}
	s.bgWG.Go("guest-service-token-email", func() {
		ctx, cancel := context.WithTimeout(parent, 30*time.Second)
		defer cancel()
		if err := sender.Send(ctx, msg); err != nil {
			inviteAccessLog.Warn("guest service token email: send failed for account %s: %v", user.ID, logger.SanitizeLogValue(err.Error()))
			return
		}
		inviteAccessLog.Info("guest service token email: sent to account %s", user.ID)
	})
}

// ── Admin routes ────────────────────────────────────────────────────────────

// guestTokenStatusNone is the status of a list row for a user with no key
// record: eligible for a first key (active, non-admin, trusted email), nothing issued yet.
const guestTokenStatusNone = "none"

// guestTokenView is one row of the admin list. No secret, hash or client id.
type guestTokenView struct {
	UserID   string `json:"user_id"`
	Username string `json:"username,omitempty"`
	TokenID  string `json:"token_id,omitempty"`
	// Status is a database.GuestToken* status, or guestTokenStatusNone.
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
	// CreatedAt is absent on a row with no record.
	CreatedAt    *time.Time `json:"created_at,omitempty"`
	RevokedAt    *time.Time `json:"revoked_at,omitempty"`
	RevokeReason string     `json:"revoke_reason,omitempty"`
	// ReissuedAt is when an admin last reissued this guest's key.
	ReissuedAt *time.Time `json:"reissued_at,omitempty"`
	// LastSeenAt is what Cloudflare reports; absent when it did not say.
	LastSeenAt *time.Time `json:"last_seen_at,omitempty"`
	// ReissueBlocked is why the Issue / Reissue button is disabled, "" when
	// clicking it would be accepted (guestKeyRowBlocked).
	ReissueBlocked string `json:"reissue_blocked,omitempty"`
}

func (s *Server) guestTokenViews(ctx context.Context) (views []guestTokenView, lastSeenNote string, err error) {
	users := s.guestUsersForList()
	tokens, ok := database.AsCapability[database.GuestServiceTokenStore](s.storeForWiring())
	if !ok {
		return []guestTokenView{}, "", nil
	}
	recs, err := tokens.ListGuestServiceTokens()
	if err != nil {
		return nil, "", err
	}
	// ONE list call, joined on the ids we hold: nothing about any other token
	// (the owner's included) reaches the response.
	seen := map[string]*time.Time{}
	live := false
	for _, r := range recs {
		if r.TokenID != "" && r.Status != database.GuestTokenRevoked && r.Status != database.GuestTokenFailed {
			live = true
			break
		}
	}
	if live {
		if api, _, cerr := s.guestTokenClients(); cerr != nil {
			lastSeenNote = "Cloudflare was not asked: its settings are missing"
		} else if list, lerr := listWithTimeout(ctx, api); lerr != nil {
			lastSeenNote = guestTokenErrText("asking Cloudflare for last-seen times", lerr)
		} else {
			for _, t := range list {
				seen[t.ID] = t.LastSeenAt
			}
		}
	}
	deployment := s.guestKeyDeploymentBlocked()
	hasRecord := make(map[string]bool, len(recs))
	for i := range recs {
		r := &recs[i]
		hasRecord[r.UserID] = true
		created := r.CreatedAt
		v := guestTokenView{
			UserID: r.UserID, TokenID: r.TokenID, Status: r.Status, Detail: r.Detail,
			CreatedAt: &created, RevokedAt: r.RevokedAt, RevokeReason: r.RevokeReason, ReissuedAt: r.ReissuedAt,
		}
		u, uerr := users.GetUserByID(ctx, r.UserID)
		if uerr == nil && u != nil {
			v.Username = u.Username
		}
		if r.TokenID != "" {
			v.LastSeenAt = seen[r.TokenID]
		}
		_, issuing := s.guestTokens.reissueGuard.Load(r.UserID)
		v.ReissueBlocked = guestKeyRowBlocked(ctx, users, deployment, u, r, issuing)
		views = append(views, v)
	}
	views = append(views, s.guestTokenNoKeyViews(ctx, users, deployment, hasRecord)...)
	if views == nil {
		views = []guestTokenView{}
	}
	return views, lastSeenNote, nil
}

// guestServiceTokensOn reports CF_GUEST_SERVICE_TOKENS from the live settings:
// the one read of the flag for the paths that only gate on it (the claim, the
// offer, the no-key panel), so they share a single use of the config façade.
func guestServiceTokensOn() bool { return config.Snapshot().CFGuestServiceTokens }

// guestTokenNoKeyViews lists the users who could be issued a FIRST key and have
// no record: active, not an admin or the owner, with a trusted email address. It lists them only while
// CF_GUEST_SERVICE_TOKENS is on (with the flag off no key can be issued, and
// the panel stays hidden when it has nothing to show). A user the admin cannot
// issue a key to for deployment reasons is still listed, with that reason on the
// row. Sorted by username. The verified check scans the users once per
// candidate (user counts are small), under the store's lock.
func (s *Server) guestTokenNoKeyViews(ctx context.Context, users guestKeyUsers, deployment string, hasRecord map[string]bool) []guestTokenView {
	if !guestServiceTokensOn() {
		return nil
	}
	all, err := users.ListUsers(ctx)
	if err != nil {
		inviteAccessLog.Warn("guest service token list: listing users for first keys failed: %v", logger.SanitizeLogValue(err.Error()))
		return nil
	}
	var out []guestTokenView
	for i := range all {
		u := &all[i]
		if hasRecord[u.ID] || guestKeyUserBlocked(ctx, users, u) != "" || guestKeyFirstKeyBlocked(u) != "" {
			continue
		}
		blocked := deployment
		if _, issuing := s.guestTokens.reissueGuard.Load(u.ID); issuing {
			blocked = guestKeyIssuingNow
		}
		out = append(out, guestTokenView{
			UserID: u.ID, Username: u.Username, Status: guestTokenStatusNone, ReissueBlocked: blocked,
		})
	}
	sort.Slice(out, func(a, b int) bool {
		return strings.ToLower(out[a].Username) < strings.ToLower(out[b].Username)
	})
	return out
}

// handleListGuestServiceTokens handles GET /api/v1/admin/guest-service-tokens.
func (s *Server) handleListGuestServiceTokens(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	ctx, cancel := context.WithTimeout(c.Request.Context(), guestTokenTimeout)
	defer cancel()
	views, note, err := s.guestTokenViews(ctx)
	if err != nil {
		httputil.InternalError(c, "list guest service tokens", err)
		return
	}
	snap := config.Snapshot()
	httputil.RespondWithOK(c, gin.H{
		"enabled":        snap.GuestServiceTokensEnabled(),
		"flag_on":        snap.CFGuestServiceTokens,
		"last_seen_note": note,
		"tokens":         views,
	})
}

// handleRevokeGuestServiceToken handles
// POST /api/v1/admin/guest-service-tokens/:userId/revoke: an admin revokes one
// guest's token now. It runs the same revoke as a deactivation, synchronously,
// so the admin sees whether Cloudflare confirmed it.
func (s *Server) handleRevokeGuestServiceToken(c *gin.Context) {
	actor, ok := servermiddleware.CurrentUser(c)
	if !ok || actor == nil {
		httputil.RespondWithForbidden(c, "revoking a guest token needs the admin role")
		return
	}
	userID := c.Param("userId")
	if userID == "" || len(userID) > 64 {
		httputil.RespondWithBadRequest(c, "user id required")
		return
	}
	err := s.revokeGuestServiceToken(c.Request.Context(), userID, "revoked by an admin", actor.ID)
	switch {
	case errors.Is(err, errGuestTokenNone):
		httputil.RespondWithNotFound(c, "guest service token", userID)
		return
	case err != nil:
		httputil.RespondWithError(c, http.StatusBadGateway, err.Error(), "GUEST_TOKEN_REVOKE_FAILED")
		return
	}
	httputil.RespondWithOK(c, gin.H{"revoked": true, "user_id": userID})
}

// listWithTimeout is one Cloudflare list call under guestTokenListTimeout.
func listWithTimeout(ctx context.Context, api guestTokenCloudflare) ([]cfservicetoken.Token, error) {
	ctx, cancel := context.WithTimeout(ctx, guestTokenListTimeout)
	defer cancel()
	return api.List(ctx)
}

// planSampleTokenID is the placeholder token id the dry run plans for: shaped
// like a service-token id, not one of the owner's, and never created.
const planSampleTokenID = "00000000-0000-4000-8000-000000000000"

// handlePlanGuestServiceToken handles GET /api/v1/admin/guest-service-tokens/plan:
// the dry run the owner reads against the REAL books policy before enabling
// CF_GUEST_SERVICE_TOKENS. It does the one read (GET) of the policy and returns
// the exact PUT body a guest's token would produce, for a placeholder token id,
// sending nothing. It works with the flag off, so it can be run first.
func (s *Server) handlePlanGuestServiceToken(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	_, policy, err := s.guestTokenClients()
	if err != nil {
		httputil.RespondWithError(c, http.StatusConflict, "the Cloudflare settings are missing or invalid: "+logger.SanitizeLogValue(err.Error()), "GUEST_TOKEN_NOT_CONFIGURED")
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), guestTokenListTimeout)
	defer cancel()
	body, res, err := policy.PlanServiceToken(ctx, planSampleTokenID)
	if err != nil {
		httputil.RespondWithError(c, http.StatusBadGateway, guestTokenErrText("reading the books policy", err), "GUEST_TOKEN_PLAN_FAILED")
		return
	}
	out := gin.H{
		"sample_token_id": planSampleTokenID,
		"result":          string(res),
		"note":            "Nothing was sent to Cloudflare except a read of the policy. A real mint adds one rule like this for the guest's own token id; every existing rule must appear unchanged.",
	}
	if body != nil {
		out["policy_put_body"] = json.RawMessage(body)
	}
	httputil.RespondWithOK(c, out)
}
