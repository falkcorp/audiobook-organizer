// file: internal/server/authbridge/accesstest/accesstest.go
// guid: 28566183-ce5e-4e2b-b3cf-166a95433ce5

// Package accesstest is a test double of core's account resolver for a verified
// Cloudflare Access person.
package accesstest

import (
	"context"
	"slices"

	coreauth "github.com/falkcorp/mediacore/auth"
	"github.com/falkcorp/mediacore/auth/oidc"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/server/authbridge"
)

// Store is the accounts a test keeps.
type Store interface {
	GetOAuthIdentityByProviderSubject(provider, subject string) (*database.OAuthIdentity, error)
	CreateOAuthIdentity(identity *database.OAuthIdentity) (*database.OAuthIdentity, error)
	GetUserByVerifiedEmail(email string) (*database.User, error)
	GetUserByID(id string) (*database.User, error)
	CreateUser(username, email, passwordHashAlgo, passwordHash string, roles []string, status string) (*database.User, error)
}

const provider = "cfaccess"

// AllowList admits a verified person whose address is one of allowed, in core's
// order: the account linked to the subject, else the one that holds the verified
// address, else a new viewer.
func AllowList(store Store, allowed ...string) authbridge.AccessResolver {
	return func(_ context.Context, c authbridge.AccessClaims) (*coreauth.User, error) {
		if !c.EmailVerified {
			return nil, oidc.ErrEmailNotVerified
		}
		if !slices.ContainsFunc(allowed, func(a string) bool { return coreauth.SameEmail(a, c.Email) }) {
			return nil, oidc.ErrEmailNotAllowed
		}
		link, err := store.GetOAuthIdentityByProviderSubject(provider, c.Subject)
		if err != nil {
			return nil, err
		}
		if link != nil {
			return answer(store.GetUserByID(link.UserID))
		}
		u, err := store.GetUserByVerifiedEmail(c.Email)
		if err != nil {
			return nil, err
		}
		if u == nil {
			if u, err = store.CreateUser(coreauth.NormalizeEmail(c.Email), c.Email, "", "", []string{"viewer"}, "active"); err != nil {
				return nil, err
			}
		}
		if _, err := store.CreateOAuthIdentity(&database.OAuthIdentity{Provider: provider, Subject: c.Subject, Email: c.Email, UserID: u.ID}); err != nil {
			return nil, err
		}
		return answer(u, nil)
	}
}

func answer(u *database.User, err error) (*coreauth.User, error) {
	if err != nil || u == nil {
		return nil, err
	}
	return &coreauth.User{
		ID: coreauth.UserID(u.ID), Username: u.Username, Email: u.Email,
		Status: coreauth.UserStatus(u.Status), CredentialEpoch: u.CredentialEpoch, CreatedAt: u.CreatedAt,
	}, nil
}
