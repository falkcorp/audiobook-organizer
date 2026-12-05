// file: core/auth/store.go
// version: 1.1.0
// guid: c69ddd70-3f1b-4605-9604-d1be29ba81d9
// last-edited: 2026-11-21

package auth

import (
	"context"
	"iter"
	"net/netip"
	"time"

	"github.com/falkcorp/mediacore/storage"
)

// Store is the identity store (05-authn §3.4). It is SDK, frozen by the
// API-stability gate, because other apps and coretest build on it. Core's
// implementation, core/internal/authstore, keeps every record in the core
// keyspace c/auth/ (§11 "Native store"), and it is the only implementation the
// kernel builds. A credential crosses the interface as the raw presented
// value: the store mints mcs_/mck_/mcb_/mci_/mct_ values and keeps only their
// SHA-256 (§4.1). Core enforces its invariants above the interface:
// never-empty key scopes, status, epoch and expiry checks, dominance.
// auth/authtest.StoreSuite is the conformance suite. Every write takes the
// caller's *storage.Batch, never a copy, so the staged writes commit with the
// journal line and audit record (COR2-12). Single use and lost-update safety:
// the store stages Expect(key, seen) plus Delete for every Take* over a
// Serialized family, and Expect on the bytes it read for every write derived
// from a record (DATA4-9, SEC6-3, DATA6-8, R6-5), so a write built from a
// stale read fails the commit with storage.ErrConflict instead of overwriting
// a newer record.
//
// The spec prints Store as one interface of 25 methods; core CI refuses an
// interface declaring more than 8 entries (interface-width), so Store embeds
// one interface per record family. The method set is the spec's, plus the
// members F4-02 coins (seams.d/F4-02.md): DeleteUser, GuardUser,
// ScanIdentities, ScanOneTime and DeleteOneTime. Two writers' needs are not in
// it, each on a narrow interface its one consumer holds: PasswordRehasher (the
// sign-in's rehash) and RestoreLineage (the restore hook's password lineage).
// authstore.Store implements them next to Store.
//
// A lookup of an absent record returns an error wrapping ErrNotFound.
type Store interface {
	UserStore
	SessionStore
	APIKeyStore
	OneTimeStore
	IdentityStore
	RestoreEpochStore
	MergeStore
}

// MergeStore is the merge family of Store (Admin.PlanUserMerge and
// Admin.StageUserMerge; the records a merge moves are the ones the store
// holds, so reading and re-owning them is the store's, never core's or a
// module's).
type MergeStore interface {
	// MergeRows reads every record a merge of source moves to another user, as
	// the stored bytes (the Expect value StageMerge checks): each of source's
	// API keys and linked sign-ins, and the allow-list row of source's e-mail
	// address when one exists. The rows come back in a stable order, so two
	// reads of unchanged records are equal. A record it cannot decode is an
	// error (ErrUndecodableRecord): a merge must not leave it behind.
	MergeRows(ctx context.Context, source UserID) ([]MergeRow, error)
	// StageMerge rewrites the owner of every row from source to target. Each
	// row's write is derived from the bytes in row.Seen and expects them, so a
	// record changed since MergeRows read it fails the commit with
	// storage.ErrConflict.
	StageMerge(b *storage.Batch, source, target UserID, rows []MergeRow) error
}

// Lineage is what LineageReader.PasswordLineage reads of one user's password,
// two opaque strings that are compared for equality and nothing else.
//
// For a record this store wrote, Effective is moved by SetPassword (every real
// set, reset or clear), carried unchanged by PasswordRehasher.RehashPassword
// and PutUser, and "" when there is no password. A record with no stored
// lineage (one written before lineages existed, or imported) has Effective ==
// FromHash. Effective is whatever the row stores, so a row copied in from
// elsewhere (a restore) can name any lineage next to any hash; nothing about it
// proves the hash was ever set under that lineage. FromHash does not depend on
// the stored field: it is the lineage a password set to the stored hash would
// start, so it equals another record's Effective only when that record's
// password is, or was carried forward from, this very hash.
type Lineage struct {
	Effective string
	FromHash  string
}

// PasswordRehasher is the sign-in's write of a rehash (Service.rehashPassword,
// §4.5's transparent rehash). It is not part of UserStore: only the sign-in
// path rehashes, and it is injected as Deps.Rehasher (authstore.Store).
type PasswordRehasher interface {
	// RehashPassword stages u with hash, the same password under a stronger
	// derivation, with the same version rule as UserStore.PutUser. Unlike
	// UserStore.SetPassword it is not a change of password: the user's password
	// lineage is kept as it is. The stored user must have a password; hash must
	// be a non-empty argon2id or bcrypt PHC hash (ErrBadInput otherwise).
	RehashPassword(b *storage.Batch, u *User, hash string) error
}

// LineageReader reads the password lineage of a user (see Lineage). It is the
// restore hook's read of a store, the live one (RestoreDeps.Lineage) and the
// pre-swap one (RestoreDeps.PreviousLineage).
type LineageReader interface {
	// PasswordLineage reads the opaque lineage of id's password, from one
	// decoded row (see Lineage). Compare its values for equality only. An
	// absent user is ErrNotFound.
	PasswordLineage(ctx context.Context, id UserID) (Lineage, error)
}

// RestoreLineage is the restore hook's view of the live store's password
// lineage: the read, and the one write that replaces a lineage. It is not part
// of UserStore: nothing outside the restore hook reads another store's lineage
// or sets one, so only RestoreDeps carries it (authstore.Store).
type RestoreLineage interface {
	LineageReader
	// AdoptPasswordLineage stages u with its stored password hash kept and its
	// password lineage set to lineage. The restored row's stored lineage came
	// from an archive and may name anything, so a restore that keeps the
	// password replaces it with the one the pre-swap store reads for that
	// password (LineageReader.PasswordLineage, Lineage.Effective); the restore
	// hook is the one caller that does, and the store cannot check that the
	// value came from that read, only that it is not "". The stored user must
	// have a password and lineage must not be "" (ErrBadInput); the version
	// rule is PutUser's.
	AdoptPasswordLineage(b *storage.Batch, u *User, lineage string) error
}

// UserStore is the user family of Store.
type UserStore interface {
	// PutUser stages u. u.Version must be the stored Version + 1, or 1 for a
	// user that is not stored. The password hash is kept as stored unless
	// SetPassword staged a new one; PutUser never changes it.
	PutUser(b *storage.Batch, u *User) error
	// SetPassword stages u with the PHC hash given ("" = no password), with
	// the same version rule as PutUser.
	SetPassword(b *storage.Batch, u *User, hash string) error
	// DeleteUser stages the deletion of u and its username index. u.Version
	// must equal the stored version.
	DeleteUser(b *storage.Batch, u *User) error
	// GuardUser stages an Expect that u is still stored at u.Version, so the
	// batch fails with storage.ErrConflict when the user changed first (the
	// last-admin rule reads other users through it, 05-rbac §9).
	GuardUser(b *storage.Batch, u *User) error
	GetUser(ctx context.Context, id UserID) (*User, error)
	// PasswordHash returns the stored PHC hash of id ("" when none).
	PasswordHash(ctx context.Context, id UserID) (string, error)
	UserByUsername(ctx context.Context, fold string) (*User, error)
	ScanUsers(ctx context.Context) iter.Seq2[*User, error] // an undecodable stored record yields ErrUndecodableRecord for that record only
}

// SessionStore is the session family of Store (§4.3).
type SessionStore interface {
	IssueSession(b *storage.Batch, s *SessionRecord) (token Token, err error) // mints the token and stages the record
	SessionByToken(ctx context.Context, token Token) (*SessionRecord, error)
	SessionByPublicID(ctx context.Context, id string) (*SessionRecord, error)
	ScanUserSessions(ctx context.Context, u UserID) iter.Seq2[*SessionRecord, error]
	// DeleteSession stages the deletion of s, with an Expect on the stored
	// bytes; an absent session stages nothing.
	DeleteSession(b *storage.Batch, s *SessionRecord) error
	// TouchSession records a session's last use: it changes only LastSeen on
	// the current record and stages nothing when the record is absent,
	// expired or epoch-stale, so a flush after a logout or a revoke never
	// re-creates the session (DATA6-8).
	TouchSession(b *storage.Batch, publicID string, at time.Time) error
	// RestampSession stages s with CredentialEpoch epoch (the self-service
	// password change keeps the caller's own session, §4.12).
	RestampSession(b *storage.Batch, s *SessionRecord, epoch int64) error
	// RevokeSignInsBefore deletes every session and one-time token created
	// before t (zero t: all) (§4.14 step 2).
	RevokeSignInsBefore(b *storage.Batch, t time.Time) (int, error)
}

// APIKeyStore is the API-key family of Store (§4.4).
type APIKeyStore interface {
	IssueKey(b *storage.Batch, k *APIKey) (raw Token, err error) // mints an mck_ key
	PutAPIKey(b *storage.Batch, k *APIKey) error                 // status, expiry, name
	// TouchAPIKey records a key's last use (last_used_at, last_used_ip,
	// use_count), changes only those fields and stages nothing for an absent,
	// revoked, disabled, unconfirmed or expired key; it never undoes a
	// revocation (§4.4; SEC6-3, DATA6-8, resolution R6-5).
	TouchAPIKey(b *storage.Batch, id string, at time.Time, ip netip.Addr) error
	APIKeyByToken(ctx context.Context, raw Token) (*APIKey, error)
	APIKeyByID(ctx context.Context, id string) (*APIKey, error)
	ScanAPIKeys(ctx context.Context, owner UserID) iter.Seq2[*APIKey, error] // owner "" = every key
	// DeleteAPIKey stages the deletion of k (a deleted user's keys).
	DeleteAPIKey(b *storage.Batch, k *APIKey) error
}

// OneTimeStore is the one-time token family of Store: invite, temp-login,
// bootstrap.
type OneTimeStore interface {
	IssueOneTime(b *storage.Batch, t *OneTimeToken) (token Token, err error)
	TakeOneTime(b *storage.Batch, kind OneTimeKind, token Token) (*OneTimeToken, error) // single use (above)
	// LookupOneTime reads a token without spending it (invite lookup).
	LookupOneTime(ctx context.Context, kind OneTimeKind, token Token) (*OneTimeToken, error)
	ScanOneTime(ctx context.Context, kind OneTimeKind) iter.Seq2[*OneTimeToken, error]
	// DeleteOneTime stages the deletion of the token of kind whose public ID
	// is id, with an Expect on its stored bytes.
	DeleteOneTime(b *storage.Batch, kind OneTimeKind, id string) error
	// PutOneTime stages t over the stored token of kind t.Kind whose public ID
	// is t.ID, keeping the token's stored secret hash, with an Expect on the
	// bytes it read: a take or another rewrite that lands first fails the
	// commit (storage.ErrConflict), so a rewrite can never bring back a token
	// a racing accept spent. auth.ErrNotFound when there is no such token.
	PutOneTime(b *storage.Batch, t *OneTimeToken) error
}

// IdentityStore is the external-identity and invite allow-list family of
// Store (§4.7).
type IdentityStore interface {
	PutIdentity(b *storage.Batch, id *ExternalIdentity) error
	DeleteIdentity(b *storage.Batch, id *ExternalIdentity) error
	IdentityBySubject(ctx context.Context, provider, subject string) (*ExternalIdentity, error)
	ScanIdentities(ctx context.Context, user UserID) iter.Seq2[*ExternalIdentity, error] // user "" = every identity
	InviteAllowed(ctx context.Context, email string) (bool, error)
}

// RestoreEpochRun is the one record of RestoreEpochStore: what PostRestore's
// step 3 did for one restore run, staged in the same batch as the sign-in
// deletion and the credential-epoch bump it describes.
type RestoreEpochRun struct {
	// RunKey names the restore run (RestoreDeps.RunKey).
	RunKey string
	// Bumped and SignInsDeleted are the counts the run reported, so a re-run
	// that finds its own key reports them again instead of 0.
	Bumped, SignInsDeleted int
}

// RestoreEpochStore is the restore-run family of Store: the marker that makes
// PostRestore's credential-epoch bump idempotent across a crash. A bump is a
// read-modify-write (epoch+1), so a re-run cannot tell its own committed bump
// from a stale one by looking at the users; the marker, committed with the
// bump, can.
type RestoreEpochStore interface {
	// RestoreEpochRun is the marker of the last run that bumped the epochs;
	// ok is false when no run has.
	RestoreEpochRun(ctx context.Context) (run RestoreEpochRun, ok bool, err error)
	// StageRestoreEpochRun stages r as the marker, replacing any earlier run's.
	// A batch that stages it twice fails with an error.
	StageRestoreEpochRun(b *storage.Batch, r RestoreEpochRun) error
}

// Importer is how an app's cutover step brings the identities it held before
// core into the native store, once, in the release where core auth takes over
// (ABO: step M3 of R2, §11). core/internal/authstore implements it. Every
// Import* keeps the record's ID, so app rows that reference a user or a key
// stay valid, and refuses a record that breaks a Store invariant (an unknown
// status, a key with no scopes, a key or identity whose user was not
// imported) with ErrImportRejected. There is no Import for sessions or
// one-time tokens: a cutover deletes them (§11).
type Importer interface {
	// ImportUser stores u with its stored password hash as it is (PHC
	// argon2id, bcrypt, or "" for an account without a password; §4.5) and
	// its credential epoch, so passwords and epoch-bound app tokens (ABS)
	// keep working.
	ImportUser(b *storage.Batch, u *User, passwordHash string) error
	// ImportAPIKey stores k under the SHA-256 of its raw value, which the
	// app's rows already hold, so the key verifies without being re-issued
	// (§4.1). k.Scopes are native and non-empty; status, expiry, name, owner
	// and last use are carried over.
	ImportAPIKey(b *storage.Batch, k *APIKey, tokenSHA256 [32]byte) error
	ImportIdentity(b *storage.Batch, id *ExternalIdentity) error
	ImportInviteAllow(b *storage.Batch, email string) error
}
