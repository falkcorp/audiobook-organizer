// file: internal/books/appconfig/egress.go
// guid: 3e8a1c57-4d92-4f60-b7a3-9c5d0e2f8a14

package appconfig

import (
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/config"
	coreconfig "github.com/falkcorp/mediacore/config"
)

// Credentials follow their URL.
//
// A settings write can change where a service lives while keeping what it logs in
// with: the credential is stored apart from the URL, and a blank credential in a
// write means "keep the stored one". So a write that changes a source's host and
// says nothing of its credential sends the stored key to the new host, which is
// whoever the writer names. HEAD never checked; this is a rule beyond HEAD parity.
//
// The rule: a write that changes the origin (scheme, host, port) of a URL a stored
// credential travels to is refused (ErrInvalid, naming the URL field) unless the
// same write also replaces or deletes that credential. A change to the path, query
// or case of the same origin is not a change. A service with no stored credential
// has nothing to send, so its URL is free.
//
// egressRules lists every URL-valued row of the rename table that has a
// credential, and egressExempt every other URL-valued row with the reason it has
// none (TestEgress_EveryURLRowIsClassified keeps the two complete). The class-i
// rows (openai_base_url, deluge_web_url, the Deluge RPC host, metadata_sources,
// ai_endpoints, the webhook plugin) left this settings surface at the F7-09
// flip: they are integration instances, and core's instance writes carry their
// own trust and signature rules.

// egressExempt are the URL-valued rows no stored credential travels to.
var egressExempt = map[string]string{
	"otel_exporter_otlp_endpoint": "no credential is stored for the exporter (headers are not a setting)",
	"otel_metrics_otlp_endpoint":  "no credential is stored for the exporter (headers are not a setting)",
	"whisper_remote_url":          "the remote transcription server takes no credential",
	"oauth_redirect_base_url":     "where the sign-in returns to, not a host the client secret is sent to; admin-only",
	"public_base_url":             "this server's own address; operator-only (env or file)",
	"ai_backend.local_base_url":   "a view of the ai_endpoints fold, which left the Engine at the F7-09 flip: no key stores it and no write reaches it (TODO(F7-09 stage 4): the field goes with the AI callers)",
}

// egressSecretExempt are the class-s rows whose value is not sent to a host a
// write can choose (egressRules, egressProviders and the credential and
// webhook rules below cover the rest).
var egressSecretExempt = map[string]string{
	"acoustid_api_key":           "sent to the fixed AcoustID host; no base_url setting exists for it",
	"basic_auth_password":        "an inbound credential: the server checks it, never sends it",
	"oauth_github_client_secret": "sent to the provider's fixed token endpoint; the provider list is an admin row",
	"oauth_google_client_secret": "sent to the provider's fixed token endpoint; the provider list is an admin row",
	"abs_jwt_secret":             "signs the server's own tokens; never sent",
	"smtp_password":              "its host is an operator-only passthrough value (env or file), not a settings write",
	"cf_policy_api_token":        "sent to the fixed Cloudflare API host; no base_url setting exists for it",
	// The class-i URLs these went to are integration instances since the F7-09
	// flip (M6): the instance holds its own secret ref and core's instance
	// writes guard where it goes.
	"google_books_api_key":                    "the metadata/google-books instance's secret since F7-09; its base_url is the instance's",
	"hardcover_api_token":                     "the metadata/hardcover instance's secret since F7-09; its base_url is the instance's",
	"deluge_web_password":                     "the download/deluge instance's secret since F7-09; its url is the instance's",
	"download_client.torrent.deluge.password": "the download/deluge instance's secret since F7-09; its host is the instance's",
	"plugins.webhook.settings.secret":         "the notify/webhook-<n> instances' secret since F7-09; their urls are the instances'",
}

// egressRule is one URL a credential travels to.
type egressRule struct {
	// url is the head of the URL row; the refusal names it.
	url string
	// secret is the head of the secret row the URL's host receives.
	secret string
	// origin is the origin the URL has in cfg (before the write).
	origin func(cfg config.Config) string
	// stored reports that the credential is stored in cfg.
	stored func(cfg config.Config) bool
	// openAIFallback: an empty URL stands for openai_base_url (which stands for
	// DefaultOpenAIBaseURL when empty), as the embedding client resolves it.
	openAIFallback bool
	// emptyIsDefault: an empty URL is DefaultOpenAIBaseURL (the SDK's default).
	emptyIsDefault bool
}

var egressRules = []egressRule{
	// HEAD's internal/ai/register.go: in the openai embedding modes the OpenAI key went
	// to embedding.base_url, or to the ai/openai instance's url when that was
	// empty. Since the F7-09 flip no code sends it there (embeddings go through
	// core's router), so the rule guards a stored pairing, not a live call.
	{"embedding.base_url", "openai_api_key",
		func(c config.Config) string { return openAIOrigin(c.Embedding.BaseURL, config.OpenAIBaseURL()) },
		func(c config.Config) bool { return c.OpenAIAPIKey != "" }, true, true},
}

// openAIOrigin is the origin the OpenAI key goes to when the embedding URL is
// own and the OpenAI base URL is base (each may be empty).
func openAIOrigin(own, base string) string {
	if strings.TrimSpace(own) != "" {
		return originOf(own)
	}
	if strings.TrimSpace(base) == "" {
		base = config.DefaultOpenAIBaseURL
	}
	return originOf(base)
}

// originOf is scheme://host:port of a URL, the host in lower case, the port
// explicit (443 for https, 80 for http), the userinfo, path, query and fragment
// dropped. Text that is not a URL with a host is its trimmed self, so any change
// to it is a change of origin.
func originOf(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Hostname() == "" {
		return raw
	}
	scheme, host, port := strings.ToLower(u.Scheme), strings.ToLower(u.Hostname()), u.Port()
	if port == "" {
		switch scheme {
		case "http":
			port = "80"
		case "https":
			port = "443"
		}
	}
	return scheme + "://" + host + ":" + port
}

// egressViolations are the refusals one Update earns, as field errors.
func egressViolations(before config.Config, u config.Update) []error {
	var out []error
	// A secret is supplied by a write that deletes it or sets a value other than
	// the stored one; writing back the value already stored changes nothing.
	stored := map[string]string{
		"openai_api_key":       before.OpenAIAPIKey,
		"google_books_api_key": before.GoogleBooksAPIKey,
		"hardcover_api_token":  before.HardcoverAPIToken,
		"deluge_web_password":  before.DelugeWebPassword,
	}
	supplied := func(head string) bool {
		if slices.Contains(u.Unset, head) {
			return true
		}
		raw, set := u.Set[head]
		if !set {
			return false
		}
		var v string
		return json.Unmarshal(raw, &v) != nil || v != stored[head]
	}
	for _, r := range egressRules {
		raw, touched := u.Set[r.url]
		if !touched && !slices.Contains(u.Unset, r.url) {
			continue
		}
		var next string
		if touched {
			if err := json.Unmarshal(raw, &next); err != nil {
				// Not a string: Update's own conversion of this field
				// already refuses the write with a FieldError naming it,
				// so there is no origin to compare.
				continue
			}
		}
		nextOrigin := originOf(next)
		if r.emptyIsDefault && !r.openAIFallback {
			nextOrigin = openAIOrigin("", next)
		}
		if r.openAIFallback {
			nextOrigin = openAIOrigin(next, config.OpenAIBaseURL())
		}
		if nextOrigin == r.origin(before) || !r.stored(before) || supplied(r.secret) {
			continue
		}
		out = append(out, egressError(r.url, r.secret))
	}
	return out
}

func egressError(urlHead, what string) error {
	return &coreconfig.FieldError{Path: coreconfig.Path(urlHead), Err: fmt.Errorf(
		"this changes the host the stored %s is sent to; set a new %s in the same update (or clear it) first", what, what)}
}
