// file: core/auth/errors.go
// guid: d92e3ae8-8bef-47eb-a6ac-a221aa99fd21

package auth

import (
	"errors"
	"fmt"
)

// The error block of 05-authn §3.3, plus the two store sentinels of §3.4.
// Every refusal auth returns wraps one of these, so a caller decides the
// response with errors.Is and never by matching text.
var (
	ErrNoCredential       = errors.New("auth: no credential presented")
	ErrInvalidCredentials = errors.New("auth: invalid credentials")
	ErrExpired            = errors.New("auth: credential expired")
	ErrRevoked            = errors.New("auth: credential revoked")
	ErrInactiveUser       = errors.New("auth: user not active")
	ErrStaleEpoch         = errors.New("auth: credentials changed since issue")
	ErrThrottled          = errors.New("auth: throttled")
	ErrBootstrapInvalid   = errors.New("auth: bootstrap token invalid, expired or spent")
	ErrScopeEscalation    = errors.New("auth: requested scopes exceed caller's")
	ErrDominance          = errors.New("auth: actor does not dominate the target user") // wraps rbac.ErrDominance
	ErrLastAdmin          = errors.New("auth: change would leave no active core:admin holder")
	ErrEmailInUse         = errors.New("auth: email belongs to an account this provider may not link")
	// ErrEmailNotPlain: the address is not printable ASCII, or differs from its
	// normalized form by more than case (see PlainEmail). NormalizeEmail folds
	// compatibility characters (the Kelvin sign, fullwidth letters) onto ASCII,
	// so a different identity at the provider, or a typed look-alike, could
	// otherwise read as another person's address. The OIDC resolver and the
	// profile writer both refuse with it.
	ErrEmailNotPlain    = errors.New("auth: the e-mail is not a plain ASCII address")
	ErrStoreUnavailable = errors.New("auth: credential store unavailable")
	ErrMergeConflict    = errors.New("auth: an identity row changed since the merge preview")
	ErrConfined         = errors.New("auth: confined credential outside its scopes")
	ErrResetRequired    = errors.New("auth: password reset required before password sign-in")
	ErrMethodSpec       = errors.New("auth: compat method must be <moduleID>.<name>, non-interactive, without credential or owner rights")
)

// Errors coined by F4-02 (seams.d/F4-02.md): refusals the §3.2 methods need
// that the spec's block does not name.
var (
	// ErrDenied: the actor lacks the permission or the method the action
	// needs (core:users.manage, an interactive method, its own user).
	ErrDenied = errors.New("auth: actor may not perform this action")
	// ErrKeyRevoked: a status change out of revoked, or from
	// needs_confirmation to anything but active or revoked (409 key_revoked,
	// §4.4).
	ErrKeyRevoked = errors.New("auth: revoked key status is terminal")
	// ErrBadInput: a malformed request (an empty username, a short password,
	// an expiry above the maximum, an unknown status).
	ErrBadInput = errors.New("auth: invalid input")
	// ErrCurrentPasswordRequired: a password change that does not give the
	// current password. It is an ErrBadInput.
	ErrCurrentPasswordRequired = fmt.Errorf("%w: the current password is required", ErrBadInput)
	// ErrBusy: the password-hashing semaphore was not free within the wait
	// bound (503 busy, §6).
	ErrBusy = errors.New("auth: password hashing busy")
	// ErrContended: a write that gives a user a role (CreateUser, SetRoles, an
	// accepted invite, a first OIDC sign-in), or any other commit retried on
	// conflict, lost every one of its tries to other writers
	// (F4-02-ROLE-GUARD r2: all of them bump one role-claim counter and read
	// the role-set generation, so they conflict with each other and with role
	// writes). Nothing was written and the same request is expected to land
	// later; it wraps storage.ErrConflict, and authhttp answers 503 busy with
	// a Retry-After, never a 500.
	ErrContended = errors.New("auth: the write kept conflicting with others; retry")
	// ErrUserExists: a username or e-mail another account holds.
	ErrUserExists = errors.New("auth: user exists")
	// ErrNotFound: the user, key, session or invite named does not exist.
	ErrNotFound = errors.New("auth: not found")
	// ErrSetupClosed: setup once a user exists, or without the bootstrap
	// token from a non-local caller (§4.6 items 3-4).
	ErrSetupClosed = errors.New("auth: setup is not available")
	// ErrMergedAway: enabling an account that an admin user merge folded into
	// another account (User.MergedInto). It stays disabled (409 merged_away).
	ErrMergedAway = errors.New("auth: this account was merged into another and stays disabled")
	// ErrInviteInvalid: an invite that is unknown, spent, expired, or whose
	// creator may no longer assign its role (SEC3-2).
	ErrInviteInvalid = errors.New("auth: invite invalid")
)

// ErrExtensionUnavailable is what an identity extension's Authenticate returns
// when it could not decide a request for a reason of its own, not because the
// credential is bad: its IdP's key set could not be fetched, its backend is
// down (05-authn §6, "Extension authenticator internal error"). Stage 12
// treats it as ErrNoCredential: it logs a warning, counts
// mediacore_auth_extension_errors_total{extension}, and the next
// authenticator runs, so an outage of an optional IdP cannot lock out
// password and key users. It opens only the extension: the extension granted
// nothing, and whatever the request carries is still decided by the methods
// after it. A presented assertion that verifies false (bad signature,
// audience, issuer or expiry) must NOT be reported with this error: that is a
// refusal and ends authentication with 401 (SEC-12). An extension that cannot
// tell the two apart must report the refusal.
var ErrExtensionUnavailable = errors.New("auth: identity extension unavailable")

// ErrUndecodableRecord: a stored identity record the store cannot decode. It
// is per record (§3.4): a scan yields it for that record and goes on, and
// auth treats the record as restricted (user inactive, key refused, §6).
var ErrUndecodableRecord = errors.New("auth: stored identity record cannot be decoded")

// ErrImportRejected: an Importer refused a record that breaks a Store
// invariant (§3.4).
var ErrImportRejected = errors.New("auth: imported record breaks an identity store invariant")

// ErrMergeRefused is what a MergeRefusal matches: a merge core refused for a
// reason of its own, not for a missing right or a changed record. Callers read
// the reason with errors.As(&*MergeRefusal).
var ErrMergeRefused = errors.New("auth: merge refused")

// The reasons of a MergeRefusal (Code).
const (
	// RefusedAlreadyMerged: the source was merged into another account before.
	RefusedAlreadyMerged = "already_merged"
	// RefusedNoSignIn: after the merge the target would have no way to sign in
	// (no password and no linked sign-in, counting the ones the merge moves).
	RefusedNoSignIn = "no_sign_in"
	// RefusedEmailLinkable: the merge would give a target that is not an admin
	// and has no password a verified address it did not hold verified before,
	// which an OIDC sign-in with that address would then auto-link to the
	// target (oidc.Resolver.linkByEmail links only such a holder). HEAD cannot
	// reach this, its plan requires an admin survivor; core refuses it rather
	// than make an address linkable that was not.
	RefusedEmailLinkable = "email_linkable"
)

// MergeRefusal is the refusal of a merge for a reason that is not one of the
// package's sentinels: Code is one of the Refused* constants and Detail a
// sentence with no secret in it. It matches ErrMergeRefused.
type MergeRefusal struct {
	Code   string
	Detail string
}

func (e *MergeRefusal) Error() string { return "auth: merge refused (" + e.Code + "): " + e.Detail }

// Is reports whether target is ErrMergeRefused.
func (e *MergeRefusal) Is(target error) bool { return target == ErrMergeRefused }

// PasswordTooShortError is the refusal of a new password that is missing or
// shorter than core.auth.password.min_length. It is an ErrBadInput; Min lets
// the answer tell the person what to type instead.
type PasswordTooShortError struct{ Min int }

func (e *PasswordTooShortError) Error() string {
	return fmt.Sprintf("%v: a password must be at least %d characters", ErrBadInput, e.Min)
}

func (e *PasswordTooShortError) Unwrap() error { return ErrBadInput }
