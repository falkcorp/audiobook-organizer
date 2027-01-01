// file: core/auth/key_kind.go
// guid: 2c3163ca-3f90-4169-8150-176a99567f33

package auth

import (
	"context"
	"slices"
	"time"

	"github.com/falkcorp/mediacore/audit"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/storage"
)

// KeyKind is the sort of an API key. Each native kind has its own prefix, and
// core.auth.apikey.block refuses a whole kind at once.
type KeyKind string

const (
	// KeyPersonal is a key a person made for a script or an app (mck_).
	KeyPersonal KeyKind = "personal"
	// KeyAIApp is a key a person made for an AI app (mcp_).
	KeyAIApp KeyKind = "ai"
	// KeyBootstrap is the admin key a bootstrap token buys (mca_), and any key
	// made with one.
	KeyBootstrap KeyKind = "bootstrap"
	// KeyStartup is the read-only key each start makes (mcr_).
	KeyStartup KeyKind = "startup"
	// KeyImported is a key the app imported at its identity cutover. It keeps
	// the app's prefix and is never minted.
	KeyImported KeyKind = "imported"
)

// Prefix is the prefix a key of kind k is minted with; false for a kind that
// is not minted.
func (k KeyKind) Prefix() (CredentialKind, bool) {
	switch k {
	case KeyPersonal:
		return KindKey, true
	case KeyAIApp:
		return KindAIKey, true
	case KeyBootstrap:
		return KindBootstrapKey, true
	case KeyStartup:
		return KindStartupKey, true
	}
	return "", false
}

// Automatic reports that the server makes keys of kind k by itself.
func (k KeyKind) Automatic() bool { return k == KeyBootstrap || k == KeyStartup }

// EffectiveKind is k's kind. A key stored before kinds existed has none, so the
// two automatic ones are told by what core gave them: the start-up key by its
// name, the bootstrap key by its name, its admin scope and its short life (a
// person may have named a key "bootstrap" too).
func (k *APIKey) EffectiveKind() KeyKind {
	switch {
	case k.Kind != "":
		return k.Kind
	case k.Name == ReadOnlyKeyName:
		return KeyStartup
	case k.Name == bootstrapKeyName && slices.Contains(k.Scopes, rbac.CoreAdmin) &&
		!k.ExpiresAt.IsZero() && k.ExpiresAt.Sub(k.CreatedAt) <= MaxBootstrapKeyTTL:
		return KeyBootstrap
	case k.Imported:
		return KeyImported
	}
	return KeyPersonal
}

// Expired reports that k ran out before anyone revoked it, whether or not
// CloseExpiredKeys has closed its record yet.
func (k *APIKey) Expired(now time.Time) bool {
	if k.ExpiresAt.IsZero() {
		return false
	}
	if k.Status == KeyRevoked {
		return !k.RevokedAt.Before(k.ExpiresAt)
	}
	return !now.Before(k.ExpiresAt)
}

// Ended reports that k can never work again: revoked or expired.
func (k *APIKey) Ended(now time.Time) bool { return k.Status == KeyRevoked || k.Expired(now) }

// closeExpiredBatch bounds one commit of CloseExpiredKeys.
const closeExpiredBatch = 100

// CloseExpiredKeys closes the record of every key past its expiry and returns
// how many it closed. A closed record has the terminal status, revoked, with
// its expiry as the revocation time, which Expired tells from a revocation;
// the audit log says core.apikey.expire. No revocation is journaled: a
// restored archive holds the same expiry, so the key stays dead there too.
func (s *Service) CloseExpiredKeys(ctx context.Context) (int, error) {
	total := 0
	for {
		n := 0
		err := s.commitRetrying(ctx, func(b *storage.Batch) error {
			n = 0
			now := s.now().UTC()
			for k, err := range s.d.Store.ScanAPIKeys(ctx, "") {
				if err != nil {
					if s.leftUndecodable("apikey", "", err) {
						continue
					}
					return err
				}
				if k.Status == KeyRevoked || !k.Expired(now) {
					continue
				}
				next := *k
				next.Status, next.RevokedAt, next.Version = KeyRevoked, k.ExpiresAt, k.Version+1
				if err := s.d.Store.PutAPIKey(b, &next); err != nil {
					return err
				}
				if err := s.d.Audit.RecordIn(ctx, b, audit.Event{
					Action: actionAPIKeyExpire, Outcome: audit.Success, Target: ref(refKindAPIKey, k.ID),
					Details: map[string]any{
						"owner": string(k.Owner), "name": k.Name, "kind": string(k.EffectiveKind()),
						"from": string(k.Status), "expired_at": k.ExpiresAt.UTC().Format(time.RFC3339),
					},
				}); err != nil {
					return err
				}
				if n++; n == closeExpiredBatch {
					break
				}
			}
			return nil
		})
		if err != nil {
			return total, err
		}
		if total += n; n < closeExpiredBatch {
			return total, nil
		}
	}
}
