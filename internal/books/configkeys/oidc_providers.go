// file: internal/books/configkeys/oidc_providers.go
// guid: 31f821cd-2f69-4d8c-8e8c-e96a77d75802

package configkeys

import (
	"strings"

	"github.com/falkcorp/mediacore/secrets"
)

// OIDCFold is the oauth_* rows' values: HEAD's flat sign-in settings, which
// fold into core.auth.oidc.providers (05-authn). M2 built it from HEAD's blob;
// the config view builds it from the flat names an operator still writes.
type OIDCFold struct {
	Seen    bool
	Enabled bool
	IDs     map[string]string
	Emails  string
	Role    string
}

// Add records one fold row's value.
func (f *OIDCFold) Add(head string, val any) {
	if f.IDs == nil {
		f.IDs = map[string]string{}
	}
	f.Seen = true
	s, _ := val.(string)
	switch head {
	case oauthEnabled:
		f.Enabled, _ = val.(bool)
	case "oauth_github_client_id":
		f.IDs["github"] = s
	case "oauth_google_client_id":
		f.IDs["google"] = s
	case oauthEmails:
		f.Emails = s
	case oauthDefaultRole:
		f.Role = s
	}
}

// AllowedEmails is Emails split on commas, blanks dropped.
func (f *OIDCFold) AllowedEmails() []string {
	var emails []string
	for e := range strings.SplitSeq(f.Emails, ",") {
		if e = strings.TrimSpace(e); e != "" {
			emails = append(emails, e)
		}
	}
	return emails
}

// OIDCProvider is one of the two providers HEAD's sign-in knows, with the
// secret its client_secret reference names (05-config §1.12.3).
type OIDCProvider struct {
	ID, Kind, Issuer, Secret string
}

// OIDCProviders are HEAD's two sign-in providers, in entry order.
var OIDCProviders = []OIDCProvider{
	{"github", "github", "", "core.auth.oidc.github.client_secret"},
	{"google", "oidc", "https://accounts.google.com", "core.auth.oidc.google.client_secret"},
}

// Entry is p's core.auth.oidc.providers entry for client id id. Core's schema
// for a provider entry requires issuer, scopes, allowed_emails,
// allowed_domains and link_existing_by_email to be present (authOIDCProvider
// has no omitempty on them), so an entry without them is refused whole and
// sign-in goes off. An empty allow-list is written out as [], which admits
// nobody, HEAD's meaning of an empty oauth_allowed_emails; the other three
// take the zero values HEAD has no setting for. withSecret adds the
// client_secret reference (the secret was imported under its name).
func (f *OIDCFold) Entry(p OIDCProvider, id string, withSecret bool) map[string]any {
	entry := map[string]any{
		"id": p.ID, "kind": p.Kind, "client_id": id, "issuer": p.Issuer,
		"scopes": []string{}, "allowed_emails": []string{}, "allowed_domains": []string{},
		"link_existing_by_email": false,
	}
	if emails := f.AllowedEmails(); len(emails) > 0 {
		entry["allowed_emails"] = emails
	}
	if f.Role != "" {
		entry["default_role"] = f.Role
	}
	if withSecret {
		entry["client_secret"] = map[string]any{"secret": p.Secret}
	}
	return entry
}

// Entries are the provider entries f folds to: one per provider with a client
// id, and none while sign-in is disabled (an entry would turn SSO on).
// imported reports whether a provider's client secret is stored under its name.
func (f *OIDCFold) Entries(imported func(secrets.Name) bool) []any {
	if !f.Enabled {
		return nil
	}
	var entries []any
	for _, p := range OIDCProviders {
		if id := f.IDs[p.ID]; id != "" {
			entries = append(entries, f.Entry(p, id, imported(secrets.Name(p.Secret))))
		}
	}
	return entries
}
