// file: core/auth/service.go
// guid: ca90483b-e984-4a46-b126-bc0bb9aba4a5

package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/falkcorp/mediacore/audit"
	"github.com/falkcorp/mediacore/auth/password"
	"github.com/falkcorp/mediacore/backup/journal"
	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/metrics"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/storage"
)

// Defaults of the core.auth.* settings the service reads (05-authn §8).
const (
	DefaultSessionTTL  = 24 * time.Hour
	DefaultRememberTTL = 168 * time.Hour
	DefaultKeyTTL      = 720 * time.Hour
	// DefaultKeyMaxTTL is core.auth.apikey.max_ttl's default: the longest
	// lifetime a new key may ask for, three years as 1096 days, so the
	// three-year anniversary date is always reachable across a leap day (ABO
	// owner decisions, 2026-11-20; HEAD's handlers.MaxAPIKeyTTLDays is the
	// same 1096 days). Longer is ErrBadInput, never a clamp.
	DefaultKeyMaxTTL = 1096 * 24 * time.Hour
	// MaxKeyMaxTTL caps any configured core.auth.apikey.max_ttl: an operator
	// may shorten the longest key lifetime but never raise it past three
	// years, so every key still dies on its own within them.
	MaxKeyMaxTTL = 1096 * 24 * time.Hour
	// DefaultSessionCookie is core.auth.session.cookie_name's fallback; the
	// kernel passes <AppID>_session (§4.3, SEC-11).
	DefaultSessionCookie = "mediacore_session"
	// DefaultMinPasswordLength is core.auth.password.min_length's default
	// (HEAD's value, §4.5).
	DefaultMinPasswordLength = 8
	// DefaultBootstrapKeyTTL is core.auth.bootstrap.key_ttl's default: how
	// long a bootstrap-issued key lives (§4.6). A bootstrap key is a
	// full-scope admin credential handed out for one working session, so it
	// is short.
	DefaultBootstrapKeyTTL = 8 * time.Hour
	// MaxBootstrapKeyTTL caps any configured bootstrap key lifetime: a day
	// covers any session that needs the break-glass key, and a bootstrap key
	// always expires.
	MaxBootstrapKeyTTL = 24 * time.Hour
	// DefaultExtensionMaxAge is core.auth.extension_max_age's default: how
	// long an identity extension's principal stands after its AuthTime when
	// the extension asserts no expiry (a session's own default TTL).
	DefaultExtensionMaxAge = 24 * time.Hour
	// MaxExtensionMaxAge caps any configured extension max age, so a
	// principal with no asserted expiry still ends within a week (the
	// remember-me TTL's default).
	MaxExtensionMaxAge = 168 * time.Hour
	// DefaultTempLoginTTL is core.auth.temp_login.ttl's default: how long a
	// temp-login or reset link may be consumed (HEAD's 15 minutes, §4.1).
	DefaultTempLoginTTL = 15 * time.Minute
	// DefaultInviteTTL is core.auth.invite.ttl's default (HEAD's 72 hours,
	// handlers/user.go CreateInvite).
	DefaultInviteTTL = 72 * time.Hour
	conflictRetries  = 4
	// claimRetries is conflictRetries for the writes that give a user a role
	// (CreateUser, SetRoles, AcceptInvite). Every one of them bumps the one
	// role-claim counter, so two of them committing from the same read
	// conflict although they touch different users. A conflict means another
	// writer committed, so some write always makes progress and the retry
	// loop cannot livelock; sixteen attempts let a burst of sixteen such
	// writes all land, whatever the order they commit in.
	claimRetries         = 16
	auditModule          = "core"
	refKindUser          = "user"
	refKindAPIKey        = "apikey"
	refKindSession       = "session"
	permUsersManage      = rbac.Permission("core:users.manage")
	actionAPIKeyCreate   = "core.apikey.create"
	actionAPIKeyStatus   = "core.apikey.set_status"
	actionAPIKeyRevoke   = "core.apikey.revoke"
	actionAPIKeyExpire   = "core.apikey.expire"
	actionSessionRevoke  = "core.session.revoke"
	reasonNotInteractive = "not_interactive"
)

// Options is the app's compile-time auth configuration, passed as
// app.Options.Auth (06 §6.4.5). The zero value is what new apps and hello
// get.
type Options struct {
	// ImportedKeyPrefixes are the prefixes of API keys an app imported at its
	// identity cutover; the key authenticator recognises them (§4.1, §4.4;
	// ABO ["abk_"]).
	ImportedKeyPrefixes []string
	// DefaultDisabledAllowRemote is core.auth.disabled_allow_remote's default
	// (§4.11; ABO true, SEC4-8); operator layers and overrides still win.
	DefaultDisabledAllowRemote bool
	// OIDCCallbackBase is the path prefix of the OIDC/OAuth callback (§3.2,
	// §4.13); empty for hello and new apps.
	OIDCCallbackBase string
	// BootstrapTokenFile is the bootstrap token file's name directly under
	// the app's state directory (§4.6). "" is BootstrapTokenFile
	// ("bootstrap-token"), core's own name, which hello and new apps keep.
	// An app whose operators already read the token from another name sets
	// it (ABO: ".bootstrap-token", the path its sudoers rule names), so an
	// upgrade breaks no tooling that reads it. It must be a plain file name
	// (New refuses a path, "." or "..") and not ReadOnlyKeyFile.
	BootstrapTokenFile string
	// InviteSessionTTL is how long the session an accepted invite opens
	// lives (§4.13). Zero, which hello and new apps keep, gives it
	// core.auth.session.remember_ttl, as a remember-me sign-in. An app that
	// already gave invited users a longer first session sets it (ABO: 720h,
	// HEAD's 30 days), so the flip does not narrow it. It is a compile-time
	// value with no operator key: remember_ttl's default stays the same for
	// every app, and an operator who lowers remember_ttl does not shorten
	// invite sessions. It must not be negative (New refuses it).
	InviteSessionTTL time.Duration
}

// Settings are the live core.auth.* values the service reads on each call
// (05-authn §8). A zero field takes its default. Coined by F4-02
// (seams.d/F4-02.md): the kernel builds it from the config snapshot, so auth
// never imports config.
type Settings struct {
	SessionTTL    time.Duration // core.auth.session.ttl
	RememberTTL   time.Duration // core.auth.session.remember_ttl
	KeyDefaultTTL time.Duration // core.auth.apikey.default_ttl
	KeyMaxTTL     time.Duration // core.auth.apikey.max_ttl, capped at MaxKeyMaxTTL
	SessionCookie string        // core.auth.session.cookie_name
	// NoHostPrefix is core.auth.session.cookie_host_prefix=false: a Secure
	// session cookie keeps its plain name (§4.3).
	NoHostPrefix bool
	// MinPasswordLength is core.auth.password.min_length (§4.5).
	MinPasswordLength int
	// Login is the sign-in throttle's policy: core.auth.login
	// .max_failures_per_source, .window, .soft_threshold, .soft_step and
	// .soft_max (§4.9). Reloadable: the throttle takes it on every sign-in.
	// MaxKeys is not a setting and is ignored.
	Login ThrottleLimits
	// SaturatedRate and SaturatedBurst are core.auth.login.saturated_rate
	// (logins per second) and .saturated_burst: the bucket that admits
	// password sign-ins while the login ceilings are spent (§4.9). Read once,
	// by New; a value outside SaturatedLimitsValid refuses to build the
	// service, as HEAD refuses to start.
	SaturatedRate  float64
	SaturatedBurst int
	// TempLoginTTL is core.auth.temp_login.ttl: the lifetime of a temp-login
	// or reset link (§8, reloadable).
	TempLoginTTL time.Duration
	// InviteTTL is core.auth.invite.ttl: an invite's lifetime when its spec
	// names none (§8, reloadable).
	InviteTTL time.Duration
	// OwnerRequired is core.auth.owner.required (§4.8): nil takes its
	// default, true exactly when an OwnerVerifier extension is configured
	// and reports an owner set (Service.ownerRequired).
	OwnerRequired *bool
	// BootstrapKeyTTL is core.auth.bootstrap.key_ttl: the lifetime of the key
	// a bootstrap redeem mints. Zero or negative takes the 8 h default and a
	// value above MaxBootstrapKeyTTL is capped there, as HEAD's resolver did,
	// so the key always expires (reloadable).
	BootstrapKeyTTL time.Duration
	// SetupRequiresToken is core.auth.setup_requires_token (§4.6 item 3): nil
	// takes the default, true. False lets a local request (ClientInfo.Local)
	// set up without the bootstrap token.
	//
	// True together with BootstrapEnabled false leaves first-run Setup
	// unreachable: a token-bearing Setup refuses while the bootstrap switch is
	// off, no token is minted, and a tokenless Setup is refused while a token
	// is required. Nothing refuses the combination (it is behaviour, not an
	// error); to create the first admin, set one of the two the other way.
	SetupRequiresToken *bool
	// Mode is core.auth.mode (§4.11): empty or "required", or "disabled".
	// Read once, by New: it is not reloadable, so a live change can never
	// skip the start-up reachability rule. Any other value refuses to build
	// the service.
	Mode AuthMode
	// DisabledAllowRemote is core.auth.disabled_allow_remote: nil takes
	// Options.DefaultDisabledAllowRemote. Read once, by New.
	DisabledAllowRemote *bool
	// BootstrapEnabled is core.auth.bootstrap.enabled (§4.6 item 1): nil takes
	// the default, true. BootWrites reads it at start (a disabled switch
	// deletes the stored token and file); RedeemBootstrap and a token-bearing
	// Setup read it live and refuse while it is false.
	//
	// False together with SetupRequiresToken true (its default) makes
	// first-run Setup unreachable: no token exists to present and a tokenless
	// Setup is refused while one is required. Pair it with
	// SetupRequiresToken=false (a local, tokenless Setup) or leave it on.
	BootstrapEnabled *bool
	// ReadOnlyKey and ReadOnlyKeyScopes are core.auth.bootstrap.readonly_key
	// .enabled (default false) and .scopes (default ["core:system.view"]):
	// the start-up read-only key BootWrites mints (§4.6 item 6).
	ReadOnlyKey       bool
	ReadOnlyKeyScopes []rbac.Permission
	// BlockedKeyKinds are the key kinds core.auth.apikey.block refuses, read
	// live: every key of a listed kind is refused as if revoked.
	BlockedKeyKinds []KeyKind
	// ExtensionMaxAge is core.auth.extension_max_age: how long after its
	// AuthTime an identity extension's principal stands when the extension
	// asserts no ExpiresAt. Zero or negative takes the 24 h default and a value
	// above MaxExtensionMaxAge is capped there, so such a principal always
	// ends (reloadable: it applies to principals bound after the change).
	ExtensionMaxAge time.Duration
}

func (s Settings) withDefaults() Settings {
	if s.SessionTTL <= 0 {
		s.SessionTTL = DefaultSessionTTL
	}
	if s.RememberTTL <= 0 {
		s.RememberTTL = DefaultRememberTTL
	}
	if s.KeyDefaultTTL <= 0 {
		s.KeyDefaultTTL = DefaultKeyTTL
	}
	if s.KeyMaxTTL <= 0 {
		s.KeyMaxTTL = DefaultKeyMaxTTL
	}
	s.KeyMaxTTL = min(s.KeyMaxTTL, MaxKeyMaxTTL)
	// A key created without an expiry takes the default, which CreateAPIKey
	// does not hold to the maximum: cap it here, so a max_ttl below the
	// default still bounds every key.
	s.KeyDefaultTTL = min(s.KeyDefaultTTL, s.KeyMaxTTL)
	if s.MinPasswordLength <= 0 {
		s.MinPasswordLength = DefaultMinPasswordLength
	}
	if s.BootstrapKeyTTL <= 0 {
		s.BootstrapKeyTTL = DefaultBootstrapKeyTTL
	}
	s.BootstrapKeyTTL = min(s.BootstrapKeyTTL, MaxBootstrapKeyTTL)
	if s.ExtensionMaxAge <= 0 {
		s.ExtensionMaxAge = DefaultExtensionMaxAge
	}
	s.ExtensionMaxAge = min(s.ExtensionMaxAge, MaxExtensionMaxAge)
	if s.TempLoginTTL <= 0 {
		s.TempLoginTTL = DefaultTempLoginTTL
	}
	if s.InviteTTL <= 0 {
		s.InviteTTL = DefaultInviteTTL
	}
	s.Login = s.Login.withDefaults()
	// Only an unset value takes the default: a negative or NaN one is kept,
	// so New refuses it instead of quietly replacing it.
	if s.SaturatedRate == 0 {
		s.SaturatedRate = DefaultSaturatedRate
	}
	if s.SaturatedBurst == 0 {
		s.SaturatedBurst = DefaultSaturatedBurst
	}
	if s.SessionCookie == "" {
		s.SessionCookie = DefaultSessionCookie
	}
	return s
}

// Deps are the service's collaborators (05-authn §3.2). NewBatch, Settings,
// Extensions and Client are coined by F4-02 (seams.d/F4-02.md): the service
// stages every write on a batch of the identity store's own DB, reads its
// settings through a function rather than importing config, receives the
// app's identity extensions (app.Options.Authenticators) from the kernel,
// and reads the client address httpapi resolved through Client, because
// auth (L4) may not import httpapi (L6). Secrets joins with the rows that
// use it (OIDC). Invalidation events go out through OnInvalidated, a
// callback rather than the bus, as rbac's OnChange does (F4-08 A15).
type Deps struct {
	Store Store
	// Rehasher stages the password rehash a sign-in performs (§4.5); required.
	// The same authstore.Store as Store, as the narrow interface the sign-in
	// path needs: it is not part of Store.
	Rehasher    PasswordRehasher
	NewBatch    func() *storage.Batch // an indexed batch over Store's keyspace (authstore.Store.NewBatch)
	RBAC        *rbac.Service
	Audit       audit.Logger
	Revocations journal.RevocationJournal
	Settings    func() Settings // nil: every default
	Clock       func() time.Time
	Log         *slog.Logger
	Metrics     *metrics.Scope // "mediacore.auth"; nil records nothing
	// Extensions are the app's identity extensions, in any order (stage 12
	// sorts them by Order).
	Extensions []Extension
	// Hasher is the password hasher (auth/password); nil builds the
	// production one (argon2id m=64 MiB, t=3, GOMAXPROCS permits). Coined by
	// F4-02: a test passes a lowered-cost hasher it can count derivations on.
	Hasher *password.Hasher
	// StateFiles is the labelled state filesystem the bootstrap token file
	// lives in (§3.2, COR10-7); nil writes and removes no file. Redeeming the
	// token removes its file best effort.
	StateFiles StateFiles
	// Client returns a request's ClientInfo as httpapi resolved it
	// (trusted-proxy aware); nil uses the TCP peer, and HTTPS only when the
	// connection itself is TLS. A resolver sets HTTPS by the perimeter's
	// rule (core/internal/httpmw headers.go: TLS, or X-Forwarded-Proto
	// "https" from a configured trusted proxy), never from any peer's
	// header: the session cookie's name follows HTTPS (§4.3), and a
	// believed "http" would read the plain name a sibling origin can plant.
	Client func(*http.Request) ClientInfo
	// Reach reports whether a remote caller can reach the listeners (§4.11):
	// read once, by New, and only when core.auth.mode is "disabled". Nil
	// means unknown, which is treated as remote-reachable.
	Reach func() Reach
	// OnInvalidated publishes core.principal.invalidated.v1 (§4.12): the
	// kernel binds it to its bus (kernel.publishPrincipalInvalidated). The
	// service calls it once per credential a write revoked, after that
	// write's batch commits and never for a batch that does not; an empty
	// credentialID covers every credential of the user. reason is the
	// revocation's journal kind. It must not block (the bus's Publish never
	// does). Nil publishes nothing.
	OnInvalidated func(ctx context.Context, userID, credentialID, reason string)
}

// Service is core's authentication service (05-authn §3.2).
type Service struct {
	opts     Options
	d        Deps
	now      func() time.Time
	log      *slog.Logger
	hasUsers atomic.Bool
	// emailMu serialises every check that an e-mail is not verified on
	// another account with the write that depends on it (HEAD's inviteMu):
	// the store indexes usernames, not e-mails.
	emailMu sync.Mutex
	// inviteMu serialises CreateInvite's check that no open invite holds
	// the username with the invite's own write: the store indexes users'
	// names, not invites'.
	inviteMu sync.Mutex
	// setupMu serialises the two writers of a first admin, Setup and
	// RedeemBootstrap, with each other: both check that no admin exists and
	// then create one, and the store indexes usernames only.
	setupMu sync.Mutex

	// lifecycle is the one registered Lifecycle (RegisterLifecycle); nil
	// until then.
	lifecycle atomic.Pointer[Lifecycle]

	extensions []Extension
	// methods are the registered extension and compat methods; compat
	// methods join at P7 (RegisterCompat), while requests are not yet served
	// but never assumed so, hence the lock.
	methodsMu sync.RWMutex
	methods   map[Method]MethodSpec
	touches   touchTable

	// Auth-off mode (§4.11), fixed by New.
	authOff   bool
	offRemote bool
	off       offGate

	// The sign-in protections (§4.9): one instance each per Service, never
	// package state (R5).
	hasher   *password.Hasher
	met      *authMetrics
	warns    logLimiter // extension warnings, once per minute per extension
	throttle *Throttle
	ceiling  *LoginCeiling
}

// New builds the service. It reads the store once (whether any user that can
// sign in exists, for HasUsers) and writes nothing (DATA4-10).
func New(ctx context.Context, opts Options, d Deps) (*Service, error) {
	var missing []string
	if d.Store == nil {
		missing = append(missing, "Store")
	}
	if d.Rehasher == nil {
		missing = append(missing, "Rehasher")
	}
	if d.NewBatch == nil {
		missing = append(missing, "NewBatch")
	}
	if d.RBAC == nil {
		missing = append(missing, "RBAC")
	}
	if d.Audit == nil {
		missing = append(missing, "Audit")
	}
	if d.Revocations == nil {
		missing = append(missing, "Revocations")
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("auth: New: missing deps %v", missing)
	}
	s := &Service{opts: opts, d: d, now: d.Clock, log: d.Log, warns: logLimiter{every: time.Minute}}
	if s.now == nil {
		s.now = time.Now
	}
	if s.log == nil {
		s.log = slog.Default()
	}
	st := s.settings()
	if err := s.checkMode(st); err != nil {
		return nil, err
	}
	if !SaturatedLimitsValid(st.SaturatedRate, st.SaturatedBurst) {
		return nil, fmt.Errorf("%w: core.auth.login.saturated_rate must be %v to %v logins per second and saturated_burst 1 to %d",
			ErrBadInput, MinSaturatedRate, MaxSaturatedRate, MaxSaturatedBurst)
	}
	s.ceiling = NewLoginCeiling(s.now)
	s.ceiling.SetSaturatedBound(st.SaturatedRate, st.SaturatedBurst)
	s.throttle = NewThrottle(st.Login, s.now, nil)
	s.hasher = d.Hasher
	if s.hasher == nil {
		s.hasher = password.New(password.Options{})
	}
	if err := checkImportedPrefixes(opts.ImportedKeyPrefixes); err != nil {
		return nil, err
	}
	if err := checkBootstrapTokenFile(opts.BootstrapTokenFile); err != nil {
		return nil, err
	}
	if opts.InviteSessionTTL < 0 {
		return nil, fmt.Errorf("%w: Options.InviteSessionTTL %v is negative", ErrBadInput, opts.InviteSessionTTL)
	}
	s.opts.ImportedKeyPrefixes = slices.Clone(opts.ImportedKeyPrefixes)
	s.methods = map[Method]MethodSpec{}
	for _, e := range d.Extensions {
		if err := checkExtension(e); err != nil {
			return nil, err
		}
		if _, dup := s.methods[e.Spec.Method]; dup {
			return nil, fmt.Errorf("%w: extension method %q registered twice", ErrMethodSpec, e.Spec.Method)
		}
		s.methods[e.Spec.Method] = e.Spec
		s.extensions = append(s.extensions, e)
	}
	for u, err := range d.Store.ScanUsers(ctx) {
		if errors.Is(err, ErrUndecodableRecord) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrStoreUnavailable, err)
		}
		// Only the system user (SystemUserID) leaves setup open: a row in the
		// system status under any other ID is a user.
		if u.ID != SystemUserID {
			s.hasUsers.Store(true)
			break
		}
	}
	met, err := newAuthMetrics(d.Metrics, s)
	if err != nil {
		return nil, err
	}
	s.met = met
	return s, nil
}

// HasUsers reports whether any user other than _system exists (§4.2 item 1).
// It is an atomic flag set by New and by every user creation; it never reads
// the store.
func (s *Service) HasUsers() bool { return s.hasUsers.Load() }

func (s *Service) settings() Settings {
	if s.d.Settings == nil {
		return Settings{}.withDefaults()
	}
	return s.d.Settings().withDefaults()
}

// interactive reports whether m is an interactive method: core's own
// classification (Method.Interactive), or what its registration declared.
func (s *Service) interactive(m Method) bool { return s.classify(m).interactive }

// classify is m's classification: core's own for core's methods, else what
// m's registered MethodSpec declared. A method nobody registered is neither
// interactive nor allowed to change credentials (fail closed).
func (s *Service) classify(m Method) methodClass {
	c := methodClass{method: m, interactive: m.Interactive(), mayChangeCredentials: m.MayChangeCredentials()}
	s.methodsMu.RLock()
	spec, ok := s.methods[m]
	s.methodsMu.RUnlock()
	if ok {
		c.interactive = c.interactive || spec.Interactive
		c.mayChangeCredentials = c.mayChangeCredentials || spec.MayChangeCredentials
	}
	return c
}

// knownMethod reports whether m is a method the service builds principals
// for: core's credential methods and the registered extension and compat
// methods.
func (s *Service) knownMethod(m Method) bool {
	switch m {
	case MethodSession, MethodSessionDelegated, MethodAPIKey:
		return true
	}
	s.methodsMu.RLock()
	_, ok := s.methods[m]
	s.methodsMu.RUnlock()
	return ok
}

// surfaceMethod reports whether m's credential is one the app verified
// itself: an identity extension's "ext:" method or a registered compat method.
// Such a principal is refused while its user must reset a password
// (surfaceStanding).
func (s *Service) surfaceMethod(m Method) bool { return m.isExtension() || s.compatMethod(m) }

// compatMethod reports whether m is a registered app compatibility method
// (RegisterCompat): registered, and not an identity extension's "ext:" one.
func (s *Service) compatMethod(m Method) bool {
	if m.isExtension() {
		return false
	}
	s.methodsMu.RLock()
	_, ok := s.methods[m]
	s.methodsMu.RUnlock()
	return ok
}

// checkImportedPrefixes refuses an imported key prefix that overlaps a
// native one, either a prefix of the other (the empty prefix overlaps them
// all): the key authenticator would then claim session, bootstrap or
// one-time tokens as keys, or an imported value would pass for a native
// credential (§4.1).
func checkImportedPrefixes(prefixes []string) error {
	for _, p := range prefixes {
		for _, k := range nativeKinds() {
			if strings.HasPrefix(p, string(k)) || strings.HasPrefix(string(k), p) {
				return fmt.Errorf("%w: imported key prefix %q overlaps the native prefix %q", ErrBadInput, p, k)
			}
		}
	}
	return nil
}

// journalLine appends r into b, the revoking batch, before it commits
// (§4.12). An Append failure never blocks the revocation: the batch records
// a gap instead (05-backup §5B.3.6).
func (s *Service) journalLine(ctx context.Context, b *storage.Batch, r journal.Revocation) {
	r.At = s.now().UTC()
	if err := s.d.Revocations.Append(ctx, b, r); err != nil {
		s.log.Warn("auth: revocation journal append failed; recording a gap", "kind", string(r.Kind), "err", err)
		if gerr := s.d.Revocations.Gap(b, r.At); gerr != nil {
			s.log.Error("auth: revocation journal gap failed", "kind", string(r.Kind), "err", gerr)
		}
	}
}

// actorUser returns actor's user ID, or ErrDenied when actor has none.
func actorUser(actor *Principal) (UserID, error) {
	if actor == nil || actor.User == nil || actor.User.ID == "" || actor.Perms == nil {
		return "", fmt.Errorf("%w: no authenticated actor", ErrDenied)
	}
	return actor.User.ID, nil
}

// mayManage checks that actor may act on owner's records: its own, or, for
// another user, core:users.manage through an interactive method and
// dominance over that user's roles (05-rbac §4.7 rule 5; SEC-4).
func (s *Service) mayManage(ctx context.Context, actor *Principal, owner UserID) error {
	self, err := actorUser(actor)
	if err != nil {
		return err
	}
	if owner == self {
		return nil
	}
	if !actor.Perms.Has(permUsersManage) {
		return fmt.Errorf("%w: %s is needed to act on another user", ErrDenied, permUsersManage)
	}
	if !s.interactive(actor.Method) {
		return fmt.Errorf("%w: acting on another user needs an interactive sign-in", ErrDenied)
	}
	target, err := s.d.Store.GetUser(ctx, owner)
	if err != nil {
		return err
	}
	if err := s.d.RBAC.Dominates(actor.Perms, target.Roles); err != nil {
		return fmt.Errorf("%w: %w", ErrDominance, err)
	}
	return nil
}

func ref(kind, id string) entity.Ref { return entity.Ref{Module: auditModule, Kind: kind, ID: id} }

// commitRetrying runs stage over a fresh batch and commits it Sync, again on
// storage.ErrConflict (a concurrent writer of a record stage read), up to
// conflictRetries times. stage re-reads everything it decides on.
func (s *Service) commitRetrying(ctx context.Context, stage func(b *storage.Batch) error) error {
	return s.commitRetryingN(ctx, conflictRetries, stage)
}

// commitRetryingN is commitRetrying over attempts tries.
// A commit that conflicts on every try returns ErrContended wrapping the last
// conflict, so a handler answers 503 busy and not 500.
func (s *Service) commitRetryingN(ctx context.Context, attempts int, stage func(b *storage.Batch) error) error {
	return s.commitInvalidatingN(ctx, attempts, func(b *storage.Batch, _ *invalidations) error { return stage(b) })
}

// commitInvalidating is commitRetrying for a revoking write: stage also
// records, in inv, the credentials the write revokes, and they are published
// (Deps.OnInvalidated) once the attempt's commit returns nil. A stage error,
// a failed commit or a conflicting attempt publishes nothing; each retry
// starts from an empty inv, so only the attempt that commits is published.
func (s *Service) commitInvalidating(ctx context.Context, stage func(b *storage.Batch, inv *invalidations) error) error {
	return s.commitInvalidatingN(ctx, conflictRetries, stage)
}

// commitInvalidatingN is commitInvalidating over attempts tries. The
// lifecycle callbacks the committed attempt queued (Lifecycle) run when it
// returns, the batch closed and no lock of the caller's released yet: a
// caller that holds a lock a callback may need uses commitQueueingN and
// runs them itself after releasing it.
func (s *Service) commitInvalidatingN(ctx context.Context, attempts int, stage func(b *storage.Batch, inv *invalidations) error) error {
	post, err := s.commitQueueingN(ctx, attempts, stage)
	post.run(ctx)
	return err
}

// afterCommit is the lifecycle callbacks of the one attempt that committed.
type afterCommit []func(ctx context.Context)

// run calls every queued callback, in the order the write queued them. It is
// a no-op on nil: a write that never committed queued nothing that stands.
func (a afterCommit) run(ctx context.Context) {
	for _, fn := range a {
		fn(ctx)
	}
}

// commitQueueingN is commitInvalidatingN that hands back the lifecycle
// callbacks the committed attempt queued instead of running them, so the
// caller runs them (afterCommit.run) once it holds no lock a callback might
// take: UpdateProfile holds the account e-mail lock across its commit, and a
// callback that reached LockEmails, CreateUser or another profile write would
// wait on it forever. The slice is empty unless a commit succeeded: an
// attempt that conflicted, was refused or failed queued nothing that stands,
// and a retry starts from an empty list.
func (s *Service) commitQueueingN(ctx context.Context, attempts int, stage func(b *storage.Batch, inv *invalidations) error) (afterCommit, error) {
	var committed afterCommit
	err := storage.RetryOnConflict(ctx, attempts, func(ctx context.Context) (err error) {
		b := s.d.NewBatch()
		defer func() {
			if cerr := b.Close(); cerr != nil && err == nil {
				err = cerr
			}
		}()
		inv := &invalidations{}
		if err := stage(b, inv); err != nil {
			return err
		}
		if err := b.Commit(ctx, storage.Sync); err != nil {
			return err
		}
		// Published here, on the commit's own success: the deferred Close
		// can still turn the attempt's result into an error, but the
		// revocation is durable by now, and so are the callbacks' facts.
		s.publishInvalidations(ctx, inv)
		committed = inv.post
		return nil
	})
	if errors.Is(err, storage.ErrConflict) {
		return committed, fmt.Errorf("%w: %w", ErrContended, err)
	}
	return committed, err
}
