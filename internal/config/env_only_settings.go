// file: internal/config/env_only_settings.go
// guid: 3e9b1c74-5a2d-4f86-b0e7-c41d8a6f2b93

package config

import (
	"strings"
)

// Environment-only settings: invitation email and guest access, the tunnel
// and peer perimeter. (The saturated-login bound and the bootstrap key
// lifetime are core auth's settings, core.auth.login and core.auth.bootstrap;
// the Config fields that mirror them are projections nothing here reads.)
//
// Every key here is ENVIRONMENT-ONLY and carries `json:"-"` on Config, which
// buys three properties at once:
//
//   - GET /api/v1/config can never return one. Two of them are secrets (the
//     SMTP password and the Cloudflare policy API token), and the others are
//     deliberately hidden too: the SMTP username is usually a person's
//     mailbox. Settings screens and admin API responses report only whether
//     each feature is configured (InviteMailConfigured and friends), never
//     the values.
//   - The config blob never stores one, so a value can only come from the
//     operator's environment and a database dump carries none of them.
//   - PUT /api/v1/config refuses a payload naming any of them, with the same
//     "environment only" message the ABS keys get (inviteEnvOnlyKeyInUpdate),
//     instead of the generic unknown-key error.
//
// Since F3-07 their values come from the operator layers under the canonical
// names the rename table gives (ABO_INTEGRATIONS_NOTIFY_EMAIL_*,
// ABO_BOOKS_CFGUESTS_*, ABO_CORE_HTTP_*, ABO_CORE_AUTH_LOGIN_*), projected
// into these fields by books' appconfig Engine; the HEAD names refuse the
// boot by name.

// TunnelConnectorAddrs returns tunnel_connector_addrs under the read lock: one
// field, not a whole-struct Snapshot copy, because the
// login routes read it on every request. The value is a comma-separated
// list of IP addresses; an IPv6 link-local entry must carry its zone
// (fe80::5%eth0), since a link-local address is only unique per interface,
// and one without a zone is ignored with a warning. A numeric or wrong-case
// zone is normalised to the interface's name (a case-insensitive match must
// be unique); an ambiguous one is ignored with a warning, and one that names
// no interface is ignored with a warning and retried every 30 seconds.
func TunnelConnectorAddrs() string {
	mu.RLock()
	defer mu.RUnlock()
	return AppConfig.TunnelConnectorAddrs
}

// CFAccessTeam returns cf_access_team_domain under the read lock: one field, not
// a Snapshot copy, because the Content-Security-Policy builder reads it on every
// response.
func CFAccessTeam() string {
	mu.RLock()
	defer mu.RUnlock()
	return AppConfig.CFAccessTeamDomain
}

// AllowedPeerCIDRs returns allowed_peer_cidrs under the read lock: one field,
// not a Snapshot copy, because the peer allow-list reads it on every request.
// The value is a comma-separated list of CIDR networks and bare IP addresses;
// see Config.AllowedPeerCIDRs for the empty and all-invalid cases.
func AllowedPeerCIDRs() string {
	mu.RLock()
	defer mu.RUnlock()
	return AppConfig.AllowedPeerCIDRs
}

// InviteMailConfigured reports whether invitation email can be sent: a host and
// a From address are the minimum (no AUTH is a supported setup).
func (c *Config) InviteMailConfigured() bool {
	return c.SMTPHost != "" && c.SMTPFrom != ""
}

// GuestPolicySyncConfigured reports whether accepted invitees are added to the
// Cloudflare Access guest policy. All three settings are required; with any one
// missing the feature is inert.
func (c *Config) GuestPolicySyncConfigured() bool {
	return c.CFAccountID != "" && c.CFGuestsPolicyID != "" && c.CFPolicyAPIToken != ""
}

// GuestServiceTokensEnabled reports whether accepting an invitation mints a
// per-guest Cloudflare service token: the flag is on and the three settings it
// needs (account id, API token, the "books" policy id) are all present, and the
// books policy is not the guest email policy (CF_GUESTS_POLICY_ID): that one
// admits people by email, and a per-token rule written into it would mix the two
// kinds of access in a policy the email sync rewrites.
func (c *Config) GuestServiceTokensEnabled() bool {
	return c.CFGuestServiceTokens && c.CFAccountID != "" && c.CFPolicyAPIToken != "" && c.CFServiceAuthPolicyID != "" &&
		!c.GuestServiceTokensPolicyClash()
}

// GuestServiceTokensPolicyClash reports CF_SERVICE_AUTH_POLICY_ID naming the
// same policy as CF_GUESTS_POLICY_ID.
func (c *Config) GuestServiceTokensPolicyClash() bool {
	books := strings.ToLower(strings.TrimSpace(c.CFServiceAuthPolicyID))
	return books != "" && books == strings.ToLower(strings.TrimSpace(c.CFGuestsPolicyID))
}

// GuestServiceTokensMisconfigured reports the flag being on without everything
// it needs, so startup can say so instead of the feature silently doing nothing.
func (c *Config) GuestServiceTokensMisconfigured() bool {
	return c.CFGuestServiceTokens && !c.GuestServiceTokensEnabled()
}

// InviteBaseURL is the public origin invitation links are built on:
// PUBLIC_BASE_URL, else oauth_redirect_base_url, else fallback (the server's
// external URL). Trailing slashes are trimmed. Empty means links are relative.
func (c *Config) InviteBaseURL(fallback string) string {
	for _, v := range []string{c.PublicBaseURL, c.OAuthRedirectBaseURL, fallback} {
		if v = strings.TrimRight(strings.TrimSpace(v), "/"); v != "" {
			return v
		}
	}
	return ""
}
