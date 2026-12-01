// file: core/auth/restore.go
// version: 1.3.1
// guid: 2b7d94e1-6a30-4c58-b9f2-e41c8d05a763
// last-edited: 2026-11-12

package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/falkcorp/mediacore/backup/journal"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/storage"
)

// Post-restore hook and every-boot writes (05-authn §3.2, §4.14, SEC-16).

// RestoreDeps are the collaborators of PostRestore, RestrictLastAdmins and
// BootWrites. They run at P4d, before rbac.Service and auth.New exist, so
// they take the Store and the few service-level pieces they need directly.
// NewBatch, Settings, RoleGrantsAdmin and Log are coined by F4-02b
// (seams.d/F4-02.md).
type RestoreDeps struct {
	Store Store // the Store built in P4c
	// Previous is a read-only Store over the pre-swap store of a staged
	// restore (§4.14 step 3); nil when there is none.
	Previous Store
	// Lineage reads and replaces a password's lineage in Store; PreviousLineage
	// reads it in Previous. PostRestore requires both when Previous is set (a
	// restore that cannot compare lineages cannot keep a rehashed password),
	// and nothing else reads them. They are authstore.Store (the live one and
	// the pre-swap one), as the narrow interfaces the restore hook needs: they
	// are not part of Store.
	Lineage         RestoreLineage
	PreviousLineage LineageReader
	Revocations     journal.RevocationJournal // the lines the hook appends (§4.12)
	// RunKey names one restore run: "restore:<the restore intent's ID>:seq:<N>"
	// for a restore boot, or "run:<the host run ID>" for a run with no intent (a
	// replaced or external store; the kernel's hookRunKey and restrictKey); empty
	// only for a boot that is neither. A run
	// that finds its own key SKIPS work: with Journaled, a line the journal already
	// holds for this run is not appended a second time (RestrictLastAdmins), and a
	// stored RestoreEpochRun with this key means PostRestore's epoch bump already
	// committed, so it is not repeated. A skip is only as safe as the key is
	// unforgeable, so the key must come from the live host (the intent's ID and
	// the host run ID are minted from crypto/rand and kept outside the store) and
	// never from anything a restored store can carry (a journal seq, an ID kept in
	// the store). Empty
	// means never skip: every line is journaled and every epoch bumped, each run.
	RunKey string
	// Journaled reports whether the journal already holds a line equal to r in
	// kind, subject, object and detail (journal.Component.Journaled). Nil means
	// the journal cannot be asked, and RestrictLastAdmins appends every line as
	// it did before the key.
	Journaled  func(r journal.Revocation) (bool, error)
	StateFiles StateFiles // bootstrap token and read-only key files (COR10-7); nil writes no file
	// BootstrapTokenFile is Options.BootstrapTokenFile, the bootstrap token's
	// file name under the state directory; "" is BootstrapTokenFile.
	BootstrapTokenFile string
	Clock              func() time.Time
	// NewBatch is an indexed batch over Store's keyspace (authstore.Store.NewBatch).
	NewBatch func() *storage.Batch
	// Settings are the live core.auth.* values; nil takes every default.
	Settings func() Settings
	// RoleGrantsAdmin reports whether the named role's permissions grant
	// core:admin (rbac.GrantsAdmin over the stored role; an unknown role
	// grants nothing). BootWrites needs it to pick the read-only key's owner
	// before rbac.Service exists; nil means no admin can be found and the
	// key is skipped.
	RoleGrantsAdmin func(ctx context.Context, name rbac.RoleName) (bool, error)
	Log             *slog.Logger
}

// RestoreCounts is the per-family count of rows a hook revoked, deleted or
// restricted (the keys below), which audit's own hook records as
// core.restore.revoke.
type RestoreCounts map[string]int

// The RestoreCounts families.
const (
	CountKeysRevoked        = "api_keys_revoked"
	CountKeysDisabled       = "api_keys_disabled"
	CountKeysUnconfirmed    = "api_keys_unconfirmed"
	CountUsersDisabled      = "users_disabled"
	CountUsersDeleted       = "users_deleted"
	CountUsersEnabled       = "users_enabled" // user.enabled lines a clamped restore replay applied (F4-08 Q6b)
	CountPasswordsBlanked   = "passwords_blanked"
	CountIdentitiesUnlinked = "identities_unlinked"
	CountSessionsRevoked    = "sessions_revoked"
	CountSignInsDeleted     = "signins_deleted"
	CountEpochsBumped       = "epochs_bumped"
	CountUsersRestricted    = "users_restricted"
)

func (d RestoreDeps) now() time.Time {
	if d.Clock != nil {
		return d.Clock().UTC()
	}
	return time.Now().UTC()
}

func (d RestoreDeps) log() *slog.Logger {
	if d.Log != nil {
		return d.Log
	}
	return slog.Default()
}

func (d RestoreDeps) settings() Settings {
	if d.Settings == nil {
		return Settings{}.withDefaults()
	}
	return d.Settings().withDefaults()
}

func (d RestoreDeps) check(need ...string) error {
	var missing []string
	if d.Store == nil {
		missing = append(missing, "Store")
	}
	if d.NewBatch == nil {
		missing = append(missing, "NewBatch")
	}
	for _, n := range need {
		if n == "Revocations" && d.Revocations == nil {
			missing = append(missing, n)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("auth: restore: missing deps %v", missing)
	}
	return nil
}

// commit runs stage over a fresh batch and commits it Sync, again on
// storage.ErrConflict. stage re-reads everything it decides on.
func (d RestoreDeps) commit(ctx context.Context, stage func(b *storage.Batch) error) error {
	return storage.RetryOnConflict(ctx, conflictRetries, func(ctx context.Context) (err error) {
		b := d.NewBatch()
		defer func() {
			if cerr := b.Close(); cerr != nil && err == nil {
				err = cerr
			}
		}()
		if err := stage(b); err != nil {
			return err
		}
		return b.Commit(ctx, storage.Sync)
	})
}

// line appends r into b before the batch commits (§4.12): a failed Append
// records a gap instead and never blocks the restriction.
func (d RestoreDeps) line(ctx context.Context, b *storage.Batch, r journal.Revocation) {
	r.At = d.now()
	if err := d.Revocations.Append(ctx, b, r); err != nil {
		d.log().Warn("auth: revocation journal append failed; recording a gap", "kind", string(r.Kind), "err", err)
		if gerr := d.Revocations.Gap(b, r.At); gerr != nil {
			d.log().Error("auth: revocation journal gap failed", "kind", string(r.Kind), "err", gerr)
		}
	}
}

// keyRank orders key statuses by restriction (§4.14 step 3): revoked >
// needs_confirmation > disabled > active.
func keyRank(s KeyStatus) int {
	switch s {
	case KeyRevoked:
		return 3
	case KeyNeedsConfirmation:
		return 2
	case KeyDisabled:
		return 1
	}
	return 0
}

// restorePlan is one pass over the identity store: the state read, the
// restrictions decided and the lines they owe the journal. Nothing is
// written until stage.
type restorePlan struct {
	d      RestoreDeps
	now    time.Time
	counts RestoreCounts

	users     map[UserID]*User
	userDirty map[UserID]bool
	blank     map[UserID]bool // hash to blank
	// adopt is the pre-swap lineage a kept password must carry: the restored
	// row's stored lineage came from the archive, and a row that keeps its
	// password leaves the restore holding the pre-swap store's lineage, never
	// the archive's.
	adopt    map[UserID]string
	deleted  map[UserID]bool
	keys     map[string]*APIKey
	keyDirty map[string]bool
	idents   map[[2]string]*ExternalIdentity
	identDel map[[2]string]bool
	sessions []*SessionRecord // journaled session revocations to delete
	lines    []journal.Revocation
	// clamped is set when the pre-swap store's state is applied after the
	// replay (PostRestore with d.Previous): only then is a user.enabled line
	// applied, because preSwap re-disables any user whose pre-swap row is not
	// active or pending, so an enable whose batch never committed (its line is
	// written before the commit) is undone before anything is served. Every
	// other replay ignores user.enabled (restorePlan.enable).
	clamped bool
	// uncovered is set for a PostRestore whose RestoreContext carries no
	// Revocations: no journal covers the interval since the archive, so
	// nothing proves a restored row is one this host wrote. Coverage and the
	// pre-swap store are separate axes (d.Previous decides whether preSwap
	// runs at all); uncovered adds the clamps that treat the archive as
	// hostile (restorePlan.systemRows, and the blanks in preSwap). A covered
	// restore keeps the model it had: the journal and the pre-swap store are
	// what bound the archive.
	uncovered bool
}

// load reads every user, key and identity (an undecodable record is skipped:
// it cannot be named, and auth already refuses it).
func (d RestoreDeps) load(ctx context.Context) (*restorePlan, error) {
	p := &restorePlan{
		d: d, now: d.now(), counts: RestoreCounts{},
		users: map[UserID]*User{}, userDirty: map[UserID]bool{}, blank: map[UserID]bool{}, adopt: map[UserID]string{}, deleted: map[UserID]bool{},
		keys: map[string]*APIKey{}, keyDirty: map[string]bool{},
		idents: map[[2]string]*ExternalIdentity{}, identDel: map[[2]string]bool{},
	}
	for u, err := range d.Store.ScanUsers(ctx) {
		if err != nil {
			if leftUndecodable(d.log(), "user", "", err) {
				continue
			}
			return nil, fmt.Errorf("%w: %w", ErrStoreUnavailable, err)
		}
		cp := *u
		p.users[u.ID] = &cp
	}
	for k, err := range d.Store.ScanAPIKeys(ctx, "") {
		if err != nil {
			if leftUndecodable(d.log(), "apikey", "", err) {
				continue
			}
			return nil, fmt.Errorf("%w: %w", ErrStoreUnavailable, err)
		}
		cp := *k
		p.keys[k.ID] = &cp
	}
	for id, err := range d.Store.ScanIdentities(ctx, "") {
		if err != nil {
			if leftUndecodable(d.log(), "identity", "", err) {
				continue
			}
			return nil, fmt.Errorf("%w: %w", ErrStoreUnavailable, err)
		}
		p.idents[[2]string{id.Provider, id.Subject}] = id
	}
	return p, nil
}

func (p *restorePlan) count(family string) { p.counts[family]++ }

// owe records a line the hook itself owes the journal (a restriction the
// journal did not already hold).
func (p *restorePlan) owe(derived bool, r journal.Revocation) {
	if derived {
		p.lines = append(p.lines, r)
	}
}

// setKey moves key id to status st when that is more restrictive than its
// current one; a revoked key is terminal and never leaves revoked.
func (p *restorePlan) setKey(id string, st KeyStatus, derived bool) {
	k := p.keys[id]
	if k == nil || keyRank(st) <= keyRank(k.Status) {
		return
	}
	k.Status = st
	p.keyDirty[id] = true
	subject := ref(refKindAPIKey, id)
	switch st {
	case KeyRevoked:
		if k.RevokedAt.IsZero() {
			k.RevokedAt = p.now
		}
		p.count(CountKeysRevoked)
		p.owe(derived, journal.Revocation{Kind: journal.APIKeyRevoked, Subject: subject})
	case KeyNeedsConfirmation:
		p.count(CountKeysUnconfirmed)
		p.owe(derived, journal.Revocation{Kind: journal.APIKeyDisabled, Subject: subject})
	default:
		p.count(CountKeysDisabled)
		p.owe(derived, journal.Revocation{Kind: journal.APIKeyDisabled, Subject: subject})
	}
}

// disableUser disables an active or pending user and never lifts a status.
func (p *restorePlan) disableUser(id UserID, epoch int64, derived bool) {
	u := p.users[id]
	if u == nil || p.deleted[id] || id == SystemUserID {
		return
	}
	if epoch > u.CredentialEpoch {
		u.CredentialEpoch = epoch
		p.userDirty[id] = true
	}
	if u.Status == StatusDisabled {
		return
	}
	u.Status = StatusDisabled
	p.userDirty[id] = true
	p.count(CountUsersDisabled)
	p.owe(derived, journal.Revocation{Kind: journal.UserDisabled, Subject: ref(refKindUser, string(id)), Epoch: u.CredentialEpoch})
}

// carryStanding carries the pre-swap user's credential epoch and sign-in
// restrictions over the restored row, each the more restrictive of the two: a
// user who signed out everywhere, changed a password or had a key revoked
// after the archive must not get the older epoch back (a credential minted at
// the higher epoch stays refused), and a restriction set after the archive
// stays set. A raised epoch is journaled; the flags have no journal kind (the
// PasswordChanged line of a blanked hash is the one that marks a reset).
func (p *restorePlan) carryStanding(prev *User) {
	u := p.users[prev.ID]
	if u == nil || p.deleted[prev.ID] || prev.ID == SystemUserID {
		return
	}
	if prev.CredentialEpoch > u.CredentialEpoch {
		u.CredentialEpoch = prev.CredentialEpoch
		p.userDirty[u.ID] = true
		p.owe(true, journal.Revocation{Kind: journal.CredentialEpochBumped, Subject: ref(refKindUser, string(u.ID)), Epoch: u.CredentialEpoch})
	}
	if prev.SignInRestricted && !u.SignInRestricted {
		u.SignInRestricted = true
		p.userDirty[u.ID] = true
		p.count(CountUsersRestricted)
	}
	if prev.PasswordResetRequired && !u.PasswordResetRequired {
		u.PasswordResetRequired = true
		p.userDirty[u.ID] = true
	}
}

// blankPassword blanks id's restored hash and requires a reset.
func (p *restorePlan) blankPassword(id UserID, epoch int64, derived bool) {
	u := p.users[id]
	if u == nil || p.deleted[id] || id == SystemUserID {
		return
	}
	if epoch > u.CredentialEpoch {
		u.CredentialEpoch = epoch
	}
	if !p.blank[id] || !u.PasswordResetRequired {
		p.blank[id], u.PasswordResetRequired, u.HasPassword = true, true, false
		p.userDirty[id] = true
		p.count(CountPasswordsBlanked)
		p.owe(derived, journal.Revocation{Kind: journal.PasswordChanged, Subject: ref(refKindUser, string(id)), Epoch: u.CredentialEpoch})
	}
}

// unlink deletes identity link key.
func (p *restorePlan) unlink(key [2]string, derived bool) {
	id := p.idents[key]
	if id == nil || p.identDel[key] {
		return
	}
	p.identDel[key] = true
	p.count(CountIdentitiesUnlinked)
	p.owe(derived, journal.Revocation{
		Kind: journal.IdentityUnlinked, Subject: ref(refKindUser, string(id.UserID)), Detail: []string{id.Provider, id.Subject},
	})
}

// deleteUser deletes id and, at stage time, every credential it owns.
func (p *restorePlan) deleteUser(id UserID) {
	u := p.users[id]
	if u == nil || p.deleted[id] || id == SystemUserID {
		return
	}
	p.deleted[id] = true
	p.count(CountUsersDeleted)
	for kid, k := range p.keys {
		if k.Owner == id {
			delete(p.keys, kid)
		}
	}
	for key, ident := range p.idents {
		if ident.UserID == id {
			delete(p.idents, key)
		}
	}
}

// reapply applies one journaled revocation. Role kinds are rbac's hook's;
// restore, gap and restore_aborted lines name no row.
func (p *restorePlan) reapply(ctx context.Context, r journal.Revocation) error {
	switch r.Kind {
	case journal.APIKeyRevoked:
		p.setKey(r.Subject.ID, KeyRevoked, false)
	case journal.APIKeyDisabled:
		p.setKey(r.Subject.ID, KeyDisabled, false)
	case journal.UserDisabled:
		p.disableUser(UserID(r.Subject.ID), r.Epoch, false)
	case journal.UserDeleted:
		p.deleteUser(UserID(r.Subject.ID))
	case journal.UserEnabled:
		return p.enable(r)
	case journal.CredentialEpochBumped:
		if u := p.users[UserID(r.Subject.ID)]; u != nil && !p.deleted[u.ID] && r.Epoch > u.CredentialEpoch {
			u.CredentialEpoch = r.Epoch
			p.userDirty[u.ID] = true
		}
	case journal.PasswordChanged:
		p.blankPassword(UserID(r.Subject.ID), r.Epoch, false)
	case journal.IdentityUnlinked:
		// Detail is [provider] or [provider, subject]: a provider alone
		// names every link of the user at that provider.
		for key, id := range p.idents {
			switch {
			case len(r.Detail) == 0 || id.UserID != UserID(r.Subject.ID) || id.Provider != r.Detail[0]:
			case len(r.Detail) > 1 && id.Subject != r.Detail[1]:
			default:
				p.unlink(key, false)
			}
		}
	case journal.SessionRevoked:
		rec, err := p.d.Store.SessionByPublicID(ctx, r.Subject.ID)
		switch {
		case errors.Is(err, ErrNotFound), errors.Is(err, ErrUndecodableRecord):
		case err != nil:
			return fmt.Errorf("%w: %w", ErrStoreUnavailable, err)
		default:
			p.sessions = append(p.sessions, rec)
			p.count(CountSessionsRevoked)
		}
	}
	return nil
}

// enable applies a user.enabled line (F4-08 Q6b, owner ruling 2026-11-20):
// lines are applied in journal order, so an enable after a disable re-opens
// the user and a disable after an enable closes it again, whatever the lines'
// At says. A malformed line (no user subject, a non-positive epoch) is an
// error, which fails the replay and with it the boot. The line is ignored
// unless the replay is clamped (restorePlan.clamped): the same-store tail and
// the queue drain only ever hold lines whose batches did not commit, and a
// restore with no pre-swap store has nothing to prove the enable committed,
// so neither may open access. A user that is deleted (by the store or an
// earlier line), pending, in the system status or already active is left as it
// is (the system user's row is put back before the replay, by
// restorePlan.systemRows): only a disabled user is re-enabled, at the higher
// of its epoch and the line's. A disabled user marked merged into another
// (User.MergedInto) is left disabled and counted as nothing: a merged-away
// account stays disabled for good, and SetStatus refuses to enable it, so a
// replayed line must not either.
func (p *restorePlan) enable(r journal.Revocation) error {
	if r.Subject.Module != auditModule || r.Subject.Kind != refKindUser || r.Subject.ID == "" || r.Epoch <= 0 {
		return fmt.Errorf("%w: malformed %s line at seq %d (subject %q, epoch %d)",
			ErrBadInput, journal.UserEnabled, r.Seq, r.Subject.String(), r.Epoch)
	}
	if !p.clamped {
		return nil
	}
	id := UserID(r.Subject.ID)
	u := p.users[id]
	if u == nil || p.deleted[id] || u.Status != StatusDisabled || u.MergedInto != "" {
		return nil
	}
	u.Status = StatusActive
	if r.Epoch > u.CredentialEpoch {
		u.CredentialEpoch = r.Epoch
	}
	p.userDirty[id] = true
	p.count(CountUsersEnabled)
	return nil
}

// preSwap applies §4.14 step 3: the more restrictive of the restored and the
// pre-swap state, whatever the journal held.
//
// A restored key the pre-swap store does not hold is one the restore did not
// replace anything for: the restored store was served after it was placed and
// before this run (the build before the upgrade, started on it as a rollback
// does) and the key was minted there, by a credential this run revoked or not.
// Journal coverage says nothing of it, so it needs confirmation, as every key
// does when there is no coverage. A key the pre-swap store holds keeps the more
// restrictive status of the two, so a key the owner left alone stays active.
func (p *restorePlan) preSwap(ctx context.Context) error {
	prev := p.d.Previous
	heldBefore := map[string]bool{}
	for k, err := range prev.ScanAPIKeys(ctx, "") {
		if err != nil {
			if leftUndecodable(p.d.log(), "apikey", "", err) {
				continue
			}
			return fmt.Errorf("%w: pre-swap keys: %w", ErrStoreUnavailable, err)
		}
		heldBefore[k.ID] = true
		p.setKey(k.ID, k.Status, true)
	}
	for _, id := range slices.Sorted(mapKeys(p.keys)) {
		if !heldBefore[id] {
			if st := p.keys[id].Status; st == KeyActive || st == KeyDisabled {
				p.setKey(id, KeyNeedsConfirmation, true)
			}
		}
	}
	seen := map[UserID]bool{}
	for u, err := range prev.ScanUsers(ctx) {
		if err != nil {
			if leftUndecodable(p.d.log(), "user", "", err) {
				continue
			}
			return fmt.Errorf("%w: pre-swap users: %w", ErrStoreUnavailable, err)
		}
		seen[u.ID] = true
		// The system user's row is put back by systemRows, whatever either
		// store holds. Any other row is clamped whatever its status on either
		// side: the system status exempts no row but the system user's, so a
		// pre-swap row in it is "not active" (disabled below) and never a
		// reason to skip the password check.
		if p.users[u.ID] == nil || u.ID == SystemUserID {
			continue
		}
		if u.Status != StatusActive && u.Status != StatusPending {
			p.disableUser(u.ID, u.CredentialEpoch, true)
		}
		p.carryStanding(u)
		keep, adopt, err := p.keepsPassword(ctx, prev, u.ID, !p.uncovered)
		if err != nil {
			return err
		}
		// On an uncovered restore a pre-swap row in the system status that is
		// not the system user is no baseline: only an earlier restore (or an
		// import) can have put it there, and its hash is that archive's, so a
		// restored password that matches it (by hash or by lineage) proves
		// nothing.
		if !keep || (p.uncovered && u.Status == StatusSystem) {
			p.blankPassword(u.ID, u.CredentialEpoch, true)
		} else if adopt != "" && !p.deleted[u.ID] && !p.blank[u.ID] {
			// A row systemRows blanked (restored in the system status on an
			// uncovered restore) has no password left to carry a lineage.
			p.adopt[u.ID] = adopt
			p.userDirty[u.ID] = true
		}
	}
	// A user the pre-swap store no longer holds was deleted there. On an
	// uncovered restore its hash is the archive's alone, so it is blanked as
	// well: re-enabling the account must not bring back a password the
	// archive chose.
	for _, id := range slices.Sorted(mapKeys(p.users)) {
		if seen[id] || id == SystemUserID {
			continue
		}
		p.disableUser(id, 0, true)
		if p.uncovered {
			p.blankPassword(id, 0, true)
		}
	}
	kept := map[[2]string]bool{}
	for id, err := range prev.ScanIdentities(ctx, "") {
		if err != nil {
			if leftUndecodable(p.d.log(), "identity", "", err) {
				continue
			}
			return fmt.Errorf("%w: pre-swap identities: %w", ErrStoreUnavailable, err)
		}
		kept[[2]string{id.Provider, id.Subject}] = true
	}
	for key := range p.idents {
		if !kept[key] {
			p.unlink(key, true)
		}
	}
	return nil
}

// systemRows applies the one rule the system status has: it is valid for the
// system user's row (SystemUserID) and no other.
//
// The system user's row is put back to what BootWrites seeds (status system,
// no password; repairSystemRow), on every restore: rbac's hook reads the users
// next and counts an active row holding an admin role as an admin, so the row
// must not wait for the boot writes. Nothing is journaled and no reset is
// required: the row never signs in, so there is nothing to reset.
//
// On an uncovered restore, any other row in the system status came from the
// archive and is hostile: it is disabled and its password blanked, journaled,
// as a restored row the pre-swap store does not hold is. A covered restore
// leaves such a row to the journal and the pre-swap store, which now clamp it
// like any other row (every exemption is keyed on SystemUserID).
func (p *restorePlan) systemRows(ctx context.Context) error {
	if u := p.users[SystemUserID]; u != nil {
		hash, err := p.d.Store.PasswordHash(ctx, SystemUserID)
		if err != nil {
			return fmt.Errorf("%w: system user password: %w", ErrStoreUnavailable, err)
		}
		if repairSystemRow(u, hash) {
			p.blank[SystemUserID], p.userDirty[SystemUserID] = true, true
			p.d.log().Warn("auth: restore: the system user's row was not status system with no password; repaired", "user", SystemUserID)
		}
	}
	if !p.uncovered {
		return nil
	}
	for _, id := range slices.Sorted(mapKeys(p.users)) {
		if id == SystemUserID || p.users[id].Status != StatusSystem {
			continue
		}
		p.disableUser(id, 0, true)
		p.blankPassword(id, 0, true)
	}
	return nil
}

// repairSystemRow reports whether u, the system user's row whose stored hash
// is hash, differs from what BootWrites seeds on first creation (status
// system, no password), and sets u's status and HasPassword to it; the caller
// stores it with an empty hash. The stored hash alone decides "no password"
// (the store derives HasPassword from it). Both the restore hook and every boot
// use it, so the two cannot drift.
func repairSystemRow(u *User, hash string) bool {
	if u.Status == StatusSystem && hash == "" {
		return false
	}
	u.Status, u.HasPassword = StatusSystem, false
	return true
}

// keepsPassword reports whether the restored password of id may stand against
// the pre-swap store's. A sign-in after the flip rehashes a bcrypt password to
// argon2id, a new hash of the same password, so the hashes alone cannot say
// whether the password changed; a lineage can. But the restored row's stored
// lineage is not trusted on its own: it is data from the archive, and a hash
// next to a lineage it was never set under would keep a password the
// pre-swap store never held. The restored password is kept only when
//
//	(a) its hash is the pre-swap hash, or
//	(b) the lineage derived from the restored HASH is the pre-swap lineage, or
//	(c) the restore is covered (the journal accounts for the interval, so the
//	    archive is the store it claims to be) and the stored lineages match.
//
// Otherwise it is blanked, as unconfirmKeys refuses a restored key it cannot
// vouch for. The cost is a restore whose undo point was itself rehashed:
// uncovered, it blanks (fail closed).
//
// A kept password must also leave the restore holding the pre-swap lineage,
// not whatever the archive's row stored: a later restore reads this store as
// its pre-swap side, and a lineage an archive planted next to a hash that
// passed (a) or (b) would otherwise become the lineage that restore matches
// against. adopt is that lineage when the restored row's effective one is not
// already it, "" when nothing needs rewriting.
func (p *restorePlan) keepsPassword(ctx context.Context, prev Store, id UserID, covered bool) (keep bool, adopt string, err error) {
	thenHash, err := prev.PasswordHash(ctx, id)
	if err != nil {
		return false, "", fmt.Errorf("%w: pre-swap password: %w", ErrStoreUnavailable, err)
	}
	then, err := p.d.PreviousLineage.PasswordLineage(ctx, id)
	if err != nil {
		return false, "", fmt.Errorf("%w: pre-swap password: %w", ErrStoreUnavailable, err)
	}
	nowHash, err := p.d.Store.PasswordHash(ctx, id)
	if err != nil {
		return false, "", fmt.Errorf("%w: restored password: %w", ErrStoreUnavailable, err)
	}
	now, err := p.d.Lineage.PasswordLineage(ctx, id)
	if err != nil {
		return false, "", fmt.Errorf("%w: restored password: %w", ErrStoreUnavailable, err)
	}
	if !(nowHash == thenHash || now.FromHash == then.Effective || (covered && now.Effective == then.Effective)) {
		return false, "", nil
	}
	if nowHash != "" && now.Effective != then.Effective {
		adopt = then.Effective
	}
	return true, adopt, nil
}

// unconfirmKeys is the nil-coverage fallback: every restored key still active
// or disabled is refused until an admin re-enables it. A revoked key stays
// revoked (DATA4-13).
func (p *restorePlan) unconfirmKeys() {
	for _, id := range slices.Sorted(mapKeys(p.keys)) {
		if st := p.keys[id].Status; st == KeyActive || st == KeyDisabled {
			p.setKey(id, KeyNeedsConfirmation, true)
		}
	}
}

func mapKeys[K comparable, V any](m map[K]V) func(yield func(K) bool) {
	return func(yield func(K) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

// restrictUser restricts id as §4.14's restricted last admin: password hash
// blanked with a reset required, keys needs_confirmation, sign-in restricted
// (every authenticator refuses it), external-identity links deleted. A
// revoked key stays revoked.
func (p *restorePlan) restrictUser(id UserID) error {
	u := p.users[id]
	if u == nil || p.deleted[id] {
		return fmt.Errorf("%w: user %s", ErrNotFound, id)
	}
	if id == SystemUserID {
		return fmt.Errorf("%w: the system user %s cannot be restricted", ErrBadInput, id)
	}
	if !u.SignInRestricted {
		u.SignInRestricted = true
		p.userDirty[id] = true
		p.count(CountUsersRestricted)
	}
	p.blankPassword(id, 0, true)
	for _, kid := range slices.Sorted(mapKeys(p.keys)) {
		if k := p.keys[kid]; k.Owner == id && (k.Status == KeyActive || k.Status == KeyDisabled) {
			p.setKey(kid, KeyNeedsConfirmation, true)
		}
	}
	for key, ident := range p.idents {
		if ident.UserID == id {
			p.unlink(key, true)
		}
	}
	return nil
}

// keyLines makes the lines this plan owes idempotent across a crash (RunKey): each
// carries the run's key as its last Detail element, and a line the journal already
// holds for the run (the crash fell between the line and the commit that carries
// the restriction) is dropped from the plan. Only the line is dropped: every row
// the restriction changes (sign-in restricted, keys, identity links, the blanked
// hash) is staged from the store's own state, which the crash left unrestricted,
// so a durable line never stands in for the restriction. A key with no way to ask
// the journal changes nothing but the Detail.
func (p *restorePlan) keyLines() error {
	if p.d.RunKey == "" {
		return nil
	}
	kept := p.lines[:0]
	for _, r := range p.lines {
		r.Detail = append(slices.Clone(r.Detail), RunKeyDetail+p.d.RunKey)
		if p.d.Journaled != nil {
			have, err := p.d.Journaled(r)
			if err != nil {
				return fmt.Errorf("auth: ask the journal for the %s line of %s: %w", r.Kind, r.Subject.ID, err)
			}
			if have {
				continue
			}
		}
		kept = append(kept, r)
	}
	p.lines = kept
	return nil
}

// RunKeyDetail prefixes the restore run's key in the Detail of a line
// RestrictLastAdmins journals. Detail of the kinds it journals (password.changed,
// api_key.disabled, identity.unlinked) is read by position (identity.unlinked's
// first two elements), so a last element is not read by any applier.
const RunKeyDetail = "restore-run:"

// stage writes the plan into b, journal lines first.
func (p *restorePlan) stage(ctx context.Context, b *storage.Batch) error {
	st := p.d.Store
	for _, r := range p.lines {
		p.d.line(ctx, b, r)
	}
	for _, id := range slices.Sorted(mapKeys(p.deleted)) {
		u, err := st.GetUser(ctx, id)
		if err != nil {
			return err
		}
		if err := stageDeleteCredentials(ctx, st, p.d.log(), b, id); err != nil {
			return err
		}
		if err := st.DeleteUser(b, u); err != nil {
			return err
		}
	}
	for _, id := range slices.Sorted(mapKeys(p.userDirty)) {
		if p.deleted[id] {
			continue
		}
		cur, err := st.GetUser(ctx, id)
		if err != nil {
			return err
		}
		up := *p.users[id]
		up.Version, up.UpdatedAt = cur.Version+1, p.now
		if p.blank[id] {
			err = st.SetPassword(b, &up, "")
		} else if lin := p.adopt[id]; lin != "" {
			err = p.d.Lineage.AdoptPasswordLineage(b, &up, lin)
		} else {
			err = st.PutUser(b, &up)
		}
		if err != nil {
			return err
		}
	}
	for _, id := range slices.Sorted(mapKeys(p.keyDirty)) {
		k := p.keys[id]
		if k == nil {
			continue
		}
		cur, err := st.APIKeyByID(ctx, id)
		if err != nil {
			return err
		}
		next := *k
		next.Version = cur.Version + 1
		if err := st.PutAPIKey(b, &next); err != nil {
			return err
		}
	}
	for key := range p.identDel {
		if id := p.idents[key]; id != nil {
			if err := st.DeleteIdentity(b, id); err != nil {
				return err
			}
		}
	}
	for _, rec := range p.sessions {
		if p.deleted[rec.UserID] {
			continue // the user's delete took it with the rest of its credentials
		}
		if err := st.DeleteSession(b, rec); err != nil {
			return err
		}
	}
	return nil
}

// PostRestore is auth's journal.RestoreHook body (§4.14, SEC-16), run in P4d
// after the journal re-apply and before any service is built. It
//
//  0. first, on the rows as the archive left them and whatever the coverage
//     or the pre-swap store, puts the system user's row back to status system
//     with no password and, when rc.Revocations is nil (an uncovered
//     restore), disables and blanks every other row in the system status
//     (restorePlan.systemRows). The system status exempts no row but
//     SystemUserID's from any step;
//  1. re-applies every rc.Revocations line (key revokes and disables, user
//     disables and deletes with their credentials, epoch bumps, session
//     revocations; a password.changed user has the restored hash blanked and
//     a reset required; an identity.unlinked link is deleted), and, only when
//     d.Previous is set, every user.enabled line in its journal place, which
//     step 2 then clamps (restorePlan.enable);
//  2. when d.Previous is set, takes the more restrictive of the restored and
//     the pre-swap state whatever the journal held, and a restored key the
//     pre-swap store does not hold needs confirmation whether or not the
//     restore is covered; on an uncovered restore it also blanks, as well as
//     disables, a restored row the pre-swap store does not hold, and treats a
//     pre-swap row in the system status as no baseline for the restored hash.
//     When rc.Revocations is nil it then sets every restored active or
//     disabled key needs_confirmation (a revoked key stays revoked);
//  3. deletes every session and one-time token and bumps every user's epoch.
//
// It is idempotent: a crash before the restore journal reaches "applied"
// re-runs it. The restrictions it derives itself (steps 2) are journaled so a
// later restore keeps them; the lines it re-applies are already journaled.
// It returns per-family counts; audit's hook records them.
func PostRestore(ctx context.Context, d RestoreDeps, rc journal.RestoreContext) (RestoreCounts, error) {
	if err := d.check("Revocations"); err != nil {
		return nil, err
	}
	if d.Previous != nil && (d.Lineage == nil || d.PreviousLineage == nil) {
		return nil, errors.New("auth: restore: missing deps [Lineage PreviousLineage] (required when Previous is set)")
	}
	var lines []journal.Revocation
	if rc.Revocations != nil {
		for r := range rc.Revocations {
			lines = append(lines, r)
		}
	}
	counts := RestoreCounts{}
	err := d.commit(ctx, func(b *storage.Batch) error {
		p, err := d.load(ctx)
		if err != nil {
			return err
		}
		p.clamped = d.Previous != nil
		p.uncovered = rc.Revocations == nil
		// First, on the rows as the archive left them: the status it reads is
		// the archive's, before preSwap disables a row for its own reasons.
		if err := p.systemRows(ctx); err != nil {
			return err
		}
		for _, r := range lines {
			if err := p.reapply(ctx, r); err != nil {
				return err
			}
		}
		if d.Previous != nil {
			if err := p.preSwap(ctx); err != nil {
				return err
			}
		}
		if rc.Revocations == nil {
			p.unconfirmKeys()
		}
		if err := p.stage(ctx, b); err != nil {
			return err
		}
		counts = p.counts
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("auth: post-restore: %w", err)
	}
	// Step 3 commits after the restrictions: a crash between the two leaves
	// them applied and the sign-ins to be deleted on the re-run.
	//
	// The epoch bump is epoch+1, so a re-run cannot tell its own committed bump
	// from an unbumped user. The batch therefore stages the run's marker with
	// the bumps and the deletions it describes: they land together or not at
	// all, and a re-run that finds its own key skips the bump (it still deletes
	// whatever sign-ins exist) and reports the counts the first run committed.
	// A run with no key has nothing to mark, so it bumps every time.
	err = d.commit(ctx, func(b *storage.Batch) error {
		var done RestoreEpochRun
		resumed := false
		if d.RunKey != "" {
			prev, ok, err := d.Store.RestoreEpochRun(ctx)
			if err != nil {
				return err
			}
			resumed = ok && prev.RunKey == d.RunKey
			done = prev
		}
		n, err := d.Store.RevokeSignInsBefore(b, time.Time{})
		if err != nil {
			return err
		}
		if resumed {
			counts[CountSignInsDeleted], counts[CountEpochsBumped] = done.SignInsDeleted+n, done.Bumped
			return nil
		}
		bumped := 0
		for u, err := range d.Store.ScanUsers(ctx) {
			if err != nil {
				if leftUndecodable(d.log(), "user", "", err) {
					continue
				}
				return err
			}
			if u.ID == SystemUserID {
				continue
			}
			up := *u
			up.CredentialEpoch, up.Version, up.UpdatedAt = u.CredentialEpoch+1, u.Version+1, d.now()
			if err := d.Store.PutUser(b, &up); err != nil {
				return err
			}
			bumped++
		}
		if d.RunKey != "" {
			if err := d.Store.StageRestoreEpochRun(b, RestoreEpochRun{RunKey: d.RunKey, Bumped: bumped, SignInsDeleted: n}); err != nil {
				return err
			}
		}
		counts[CountSignInsDeleted], counts[CountEpochsBumped] = n, bumped
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("auth: post-restore: invalidate sign-ins: %w", err)
	}
	return counts, nil
}

// RestrictLastAdmins restricts every user in ids as §4.14's restricted last admin:
// the password hash blanked with a reset required, API keys needs_confirmation,
// SignInRestricted set so every authenticator (password, OIDC, identity
// extensions, compat) refuses it until an owner-verified reset link or the
// offline reset-password command clears it, and its external-identity links
// deleted; each restriction is journaled. rbac's restore hook and the boot
// re-apply, which decide that a re-applied demotion would remove the last active
// core:admin holder and keep the role, call it through the kernel's adapters (rbac
// cannot import auth).
//
// It restricts the whole list in ONE batch: one commit holds every user's change,
// every journal line and the head those lines stage (an append stages its own seq
// as the head, so the head is staged once, at the last line). That is the point of
// a list. rbac keeps every active holder of a role when one line would leave none,
// so a kept line can name several admins, and restricting them one commit at a time
// leaves a window after the first, with the head already at the top of the journal
// and the line that kept them below it, in which a crash leaves the others
// unrestricted and nothing to replay them from.
//
// It is idempotent, and ids may repeat (each user is restricted once). An id with
// no user is skipped: a kept admin that a later line deleted is stricter than
// restricted, and failing the boot for it would only repeat the pass. The system
// user is never skipped; it is ErrBadInput and nothing commits.
func RestrictLastAdmins(ctx context.Context, d RestoreDeps, ids []UserID) (RestoreCounts, error) {
	if err := d.check("Revocations"); err != nil {
		return nil, err
	}
	var order []UserID
	seen := map[UserID]bool{}
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			order = append(order, id)
		}
	}
	if len(order) == 0 {
		return RestoreCounts{}, nil
	}
	var counts RestoreCounts
	err := d.commit(ctx, func(b *storage.Batch) error {
		p, err := d.load(ctx)
		if err != nil {
			return err
		}
		for _, id := range order {
			if err := p.restrictUser(id); err != nil {
				if errors.Is(err, ErrNotFound) {
					d.log().Info("auth: a kept last admin no longer exists; nothing to restrict (a deleted user is stricter)", "user", id)
					continue
				}
				return err
			}
		}
		if err := p.keyLines(); err != nil {
			return err
		}
		if err := p.stage(ctx, b); err != nil {
			return err
		}
		counts = p.counts
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("auth: restrict last admins: %w", err)
	}
	return counts, nil
}
