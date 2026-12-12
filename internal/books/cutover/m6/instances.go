// file: internal/books/cutover/m6/instances.go
// version: 1.0.5
// guid: 8b6a74f6-b7ad-4baf-bb70-c1f2c5ccb49b
// last-edited: 2026-11-19

package m6

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/falkcorp/mediacore/config"
	"github.com/falkcorp/mediacore/integrations"
	"github.com/falkcorp/mediacore/integrations/ai"
	"github.com/falkcorp/mediacore/secrets"
	"github.com/falkcorp/mediacore/storage"
)

// Instance IDs of HEAD's singletons (05-metadata M1.10 migration table).
const (
	instanceDeluge = "deluge"
	instanceOpenAI = "openai"
	secretOpenAI   = secrets.Name("integrations.ai.openai.api_key")
)

// headAIEndpoint is HEAD's ai_endpoints row (internal/config/ai_endpoints.go
// AIEndpoint), frozen here.
type headAIEndpoint struct {
	ID               string            `json:"id"`
	Label            string            `json:"label"`
	Protocol         string            `json:"protocol"`
	URL              string            `json:"url"`
	ChatModel        string            `json:"chat_model"`
	EmbedModel       string            `json:"embed_model"`
	CapabilityModels map[string]string `json:"capability_models"`
	Priority         int               `json:"priority"`
	Concurrency      int               `json:"concurrency"`
	Enabled          bool              `json:"enabled"`
	Capabilities     []string          `json:"capabilities"`
	Labels           []string          `json:"labels"`
	Features         []string          `json:"features"`
	RequireGPU       bool              `json:"require_gpu"`
	AuthRef          string            `json:"auth_ref"`
	HostRoots        map[string]string `json:"host_roots"`
}

// metadataSourceLossy are the metadata_sources fields no part of M6 reads:
// credentials (M2 moved them out of the blob into the secrets store before M6 runs)
// and requires_auth (a flag HEAD derives its auth checks from; the native
// instance holds a secret ref or not). Pinned against HEAD's MetadataSource by
// TestFrozenDecoders_CoverHEADFields.
var metadataSourceLossy = []string{"credentials", "requires_auth"}

// headMetadataSource is HEAD's metadata_sources entry (internal/config/config.go
// MetadataSource), frozen here. Credentials are not read: M2 moved them out of
// the blob.
type headMetadataSource struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Enabled   bool   `json:"enabled"`
	Priority  int    `json:"priority"`
	BaseURL   string `json:"base_url"`
	RateLimit struct {
		Tier           string  `json:"tier"`
		RPS            float64 `json:"rps"`
		Burst          int     `json:"burst"`
		MaxRetries     int     `json:"max_retries"`
		TimeoutSeconds int     `json:"timeout_seconds"`
		// MaxConcurrent bounded HEAD's in-flight searches to the source in a bulk
		// fetch (metafetch.NewProviderSemaphore; unset or not positive meant
		// HEAD's default of 2). A positive value is carried into the instance's
		// Limits.MaxConcurrent, which core's metadata Chain enforces per
		// instance; otherwise the adapter's Meta.Limits supply HEAD's 2.
		MaxConcurrent int `json:"max_concurrent"`
	} `json:"rate_limit"`
}

// carriedSecret is one credential moved from the secret name M2 gave it under a
// renamed source's HEAD ID to the name under its new instance ID.
type carriedSecret struct {
	from, to secrets.Name
	field    string
	// folded: the credential is not a renamed source's but a credentials.<k> secret
	// of a source that kept its ID, bound under the field its adapter declares
	// (planCredentialFold).
	folded bool
}

// secretSet is the names the secrets store holds.
type secretSet map[secrets.Name]bool

// names loads the store's names once per group pass.
func (m *Migration) names(ctx context.Context) (secretSet, error) {
	ns, err := m.cfg.SecretNames(ctx)
	if err != nil {
		return nil, fmt.Errorf("m6: list the secrets store: %w", err)
	}
	set := secretSet{}
	for _, n := range ns {
		set[n] = true
	}
	return set, nil
}

// refsFor is the settings of ref's kind and instance that name a secret the
// store holds: every name under integrations.<kind>.<instance>. becomes the
// field of the rest of the name (api_key, credentials.api_key, password).
func refsFor(set secretSet, ref integrations.Ref) map[string]any {
	prefix := "integrations." + string(ref.Kind) + "." + string(ref.Instance) + "."
	out := map[string]any{}
	for n := range set {
		field, ok := strings.CutPrefix(string(n), prefix)
		if !ok || field == "" || field == "userinfo" {
			continue
		}
		out[field] = secrets.RefTo(n)
	}
	return out
}

// secretRefs is the start of an instance's settings: the refs to the secrets
// M2 stored for it. M2 names them with the ID HEAD gave the row
// (integrations.<kind>.<HEAD id>.<field>), so an instance whose ID is kept takes
// them by refsFor. A renamed one never takes refsFor under its new ID: at the
// cutover a name there belongs to another source (the exact-ID sibling, which
// wins the ID: groupRun.exactIDs) or to none, and binding it would send that
// credential to this source's destination. Its own credentials are carried
// from the HEAD-ID names to the new ones instead (writeInstance), except where a
// secret already sits under the new name, which is reported and left unbound.
// Digit-leading IDs have none to carry: M2 quarantined them, the name being
// invalid.
func (p *pending) secretRefs(set secretSet, ref integrations.Ref, headID string, renamed bool) map[string]any {
	if !renamed {
		return refsFor(set, ref)
	}
	headPrefix := "integrations." + string(ref.Kind) + "." + headID + "."
	for _, n := range slices.Sorted(maps.Keys(set)) {
		field, ok := strings.CutPrefix(string(n), headPrefix)
		if !ok || field == "" || field == "userinfo" {
			continue
		}
		cs := carriedSecret{from: n, to: secretName(ref, field), field: field}
		if set[cs.to] {
			p.uncarried = append(p.uncarried, cs)
			continue
		}
		p.carry = append(p.carry, cs)
	}
	return map[string]any{}
}

// droppedValue is a value M6 leaves out of an instance that is quarantined
// under KeyBlob#<member>.<path>.
type droppedValue struct {
	path  string
	value any // JSON-encoded where it is quarantined, so an encode error is returned
	// reason is the quarantine reason; reasonDroppedValue when empty.
	reason string
}

// unreadableCarried is the marker reason of a credential carried unreadable:
// see writeInstance.
const unreadableCarried = "corrupt"

// instanceID is the InstanceID of a HEAD ID: kept when it already matches, else
// lower-cased with _ as - and reported (05-metadata M1.10, last paragraph before
// "Trust carried over"), and prefixed with "id-" when it then starts with a digit.
// ok is false when even that does not match (too long, or a character core's
// grammar has no place for).
func instanceID(head string) (id integrations.InstanceID, renamed, ok bool) {
	if integrations.InstanceID(head).Validate() == nil {
		return integrations.InstanceID(head), false, true
	}
	n := integrations.InstanceID(strings.ToLower(strings.ReplaceAll(head, "_", "-")))
	// core's grammar starts with a letter (a secret name's segment must, 05-config
	// 2.3), which the spec's own grammar does not require: an ID that starts with a
	// digit gets a letter prefix (seams.d/F7-01.md, "InstanceID grammar"). M2 has
	// no secret to move for such an ID (its name is no valid secret name, so M2
	// quarantines the credential); for any other renamed ID the credentials M2
	// stored under HEAD's ID are carried to the new name by metadataInstance.
	if n != "" && n[0] >= '0' && n[0] <= '9' {
		n = digitPrefix + n
	}
	if n.Validate() != nil {
		return "", false, false
	}
	return n, true, true
}

// digitPrefix is the letter prefix an instance ID that starts with a digit gets.
const digitPrefix = "id-"

// splitUserinfo removes the userinfo of a URL setting (a credential belongs in a
// secret, never in a stored URL: core's checkURL refuses one). It returns the
// clean URL and the userinfo, and proven false when a credential cannot be ruled
// out. This is M2's splitter (internal/books/cutover/config_plan.go
// splitURLUserinfo) for the five URL fields M2 leaves in the blob for M6,
// pinned by TestSplitUserinfo against the cases F3-06 documents.
func splitUserinfo(s string) (clean, info string, proven bool) {
	if !strings.Contains(s, "@") {
		return s, "", true
	}
	u, err := url.Parse(s)
	if err != nil {
		return s, "", false
	}
	if u.User != nil {
		info = u.User.String()
		u.User = nil
		return u.String(), info, true
	}
	if authorityHasAt(s) {
		return s, "", false
	}
	return s, "", true
}

// authorityHasAt reports an @ in the part of s that would be its authority.
func authorityHasAt(s string) bool {
	rest := s
	if i := strings.Index(s, "://"); i > 0 && !strings.ContainsAny(s[:i], "/?#@") {
		rest = s[i+3:]
	} else if strings.HasPrefix(s, "//") {
		rest = s[2:]
	}
	if end := strings.IndexAny(rest, "/?#"); end >= 0 {
		rest = rest[:end]
	}
	return strings.Contains(rest, "@")
}

// pending is an instance being built, with the raw source member it came from
// (kept for quarantine) and its URL fields.
type pending struct {
	inst integrations.StoredInstance
	// member is the blob member the instance came from, and raw its JSON.
	member string
	raw    []byte
	// urls is the destination fields: settings field to its (clean) stored URL.
	urls map[string]string
	// userinfo is a credential split out of a URL field, to import as a secret.
	userinfo string
	// copyKey, when set, is the secret to copy the stored OpenAI key into.
	copyKey secrets.Name
	// operatorPair is one of the four operator-secret pairs of M1.4 step 2.
	operatorPair bool
	renamedFrom  string
	// carry is the credentials M2 stored under the HEAD ID of a renamed source,
	// to be copied to the name under its new ID.
	carry []carriedSecret
	// uncarried is the credentials of a renamed source left under the old name
	// because a secret is already stored under the new one: neither is bound.
	uncarried []carriedSecret
	// dropped is the report lines of values M6 leaves out of the instance (an AI
	// endpoint's unknown ticks and features), said once the instance is reported.
	dropped []string
	// droppedValues is the dropped values that held data the owner set (a
	// capability_models entry's model), quarantined once the instance is written
	// so the value can be recovered; a refused instance is quarantined whole.
	droppedValues []droppedValue
	// notes is the report lines about what the instance holds, said once the
	// importer has accepted it (a refused instance holds nothing).
	notes []string
	// usesOpenAIKey: the instance refers to, or copies, the stored OpenAI key.
	usesOpenAIKey bool

	// Set by finish: the signature of the effective destinations (the origin every
	// trust field is signed from) and the fields whose effective origin is not the
	// stored one.
	sig      string
	overlaid []string
}

// finish applies "Trust carried over" to p: Local with its origin for any
// instance with a destination, the secrets origin when it holds a secret, and the
// operator-secret origins for the four pairs. Every origin is the origin of the
// effective destination: the stored URL with the operator overlay eff applied
// over it, field by field (seams.d/F7-01 rows 17 and 22), so the signature core
// compares at the first boot is the one that boot will compute.
func (p *pending) finish(eff map[string]string) {
	stored := destsOf(p.urls)
	dests := maps.Clone(stored)
	for _, field := range slices.Sorted(maps.Keys(eff)) {
		raw := strings.TrimSpace(eff[field])
		if raw == "" {
			continue
		}
		if o, ok := originOf(raw); ok {
			dests[field] = o
		} else {
			// An overlay that is no origin leaves the field with none to trust.
			delete(dests, field)
		}
		if dests[field] != stored[field] {
			p.overlaid = append(p.overlaid, field)
		}
	}
	p.sig = signature(dests)
	if len(dests) > 0 {
		p.inst.Config.Local = true
		p.inst.LocalOrigin = p.sig
		if p.operatorPair {
			p.inst.OperatorSecretOrigin = maps.Clone(dests)
		}
	}
	holds := false
	for _, v := range p.inst.Config.Settings {
		if _, ok := v.(secrets.Ref); ok {
			holds = true
		}
	}
	if holds || p.copyKey != "" || p.userinfo != "" {
		p.inst.SecretsOrigin = p.sig
	}
}

// cleanURL splits userinfo out of one URL field into p and returns the URL to
// store, and false when a credential cannot be ruled out (the caller
// quarantines the member).
func (p *pending) cleanURL(field, raw string) (string, bool) {
	clean, info, proven := splitUserinfo(raw)
	if !proven {
		return "", false
	}
	if info != "" {
		p.userinfo = info
	}
	if clean != "" {
		p.urls[field] = clean
	}
	return clean, true
}

// writeInstance imports p, and the secrets it brings (the userinfo split from
// its URL and an OpenAI key copy), into the chunk batch. A refusal quarantines
// the member the instance came from, once.
func (m *Migration) writeInstance(ctx context.Context, c *chunk, p *pending, quarantined map[string]bool) (wrote bool, err error) {
	ref := p.inst.Config.Ref
	eff, err := m.cfg.Effective(ctx, ref)
	if err != nil {
		return false, fmt.Errorf("m6: the effective destinations of %s: %w", ref, err)
	}
	p.finish(eff)
	detail := string(p.inst.Config.Adapter)
	if p.renamedFrom != "" {
		detail += "; id " + p.renamedFrom + " renamed"
	}
	m.report(Entry{Kind: "instance", ID: ref.String(), Detail: detail})
	for _, d := range p.dropped {
		m.report(Entry{Kind: "note", ID: ref.String(), Detail: "dropped: " + d})
	}
	if p.inst.Config.Local {
		m.report(Entry{Kind: "trust", ID: ref.String(), Detail: "Local, origin " + p.inst.LocalOrigin})
	}
	for _, field := range p.overlaid {
		// The origin is in the trust entry above; the supplied URL is never reported.
		m.report(Entry{Kind: "note", ID: ref.String(), Detail: "the effective " + field + " is the operator's (environment or config file), not the stored one; trust is signed from it"})
	}
	for _, field := range slices.Sorted(maps.Keys(p.urls)) {
		if u, err := url.Parse(p.urls[field]); err != nil || u.Scheme == "" || u.Host == "" {
			// Kept as stored and never granted trust: the instance's own health
			// reports it misconfigured until an admin corrects it (05-metadata
			// M1.10), not a row M6 can decline.
			m.report(Entry{Kind: "note", ID: ref.String(), Detail: "misconfigured: the " + field + " does not parse as a URL; kept as stored"})
		}
	}
	b := c.batch()
	// Read the key to copy first and stage the secrets only after the instance
	// import succeeds: a refused or conflicting instance is quarantined, and a
	// secret staged for it would be left in the store with no instance.
	var copyVal string
	if p.copyKey != "" {
		val, found, err := m.cfg.SecretValue(ctx, secretOpenAI)
		switch {
		case err != nil:
			return false, fmt.Errorf("m6: read the OpenAI key: %w", err)
		case !found:
			// HEAD's key lived only in the environment, or is unreadable: no copy;
			// the instance reports integration_secret_missing until an admin stores one.
			c.note(OutcomeSecretAbsent)
			m.report(Entry{Kind: "note", ID: ref.String(), Detail: "auth_ref openai_api_key but no stored key to copy"})
			p.copyKey = ""
		default:
			copyVal = val
			p.inst.Config.Settings["api_key"] = secrets.RefTo(p.copyKey)
			p.inst.SecretsOrigin = p.sig
		}
	}
	// The credentials of a renamed source are read before the import for the same
	// reason. Each becomes a ref under the new name, readable or not: an
	// unreadable one is carried as an unreadable marker, so the renamed instance
	// reports the secret unreadable exactly as an un-renamed one keeps its ref and
	// does (TestIntegrationsMigration_UnreadableSecretReEnter). Nothing is staged
	// or reported as carried until the instance import succeeds.
	type carried struct {
		cs         carriedSecret
		val        string
		unreadable bool
	}
	var moved []carried
	for _, cs := range p.carry {
		val, found, err := m.cfg.SecretValue(ctx, cs.from)
		if err != nil {
			return false, fmt.Errorf("m6: read the credential %s of the renamed source %s: %w", cs.field, ref, err)
		}
		p.inst.Config.Settings[cs.field] = secrets.RefTo(cs.to)
		p.inst.SecretsOrigin = p.sig
		moved = append(moved, carried{cs: cs, val: val, unreadable: !found})
	}
	err = m.cfg.Integrations.ImportInstance(ctx, b, p.inst)
	switch {
	case errors.Is(err, storage.ErrImportConflict):
		return false, m.quarantineMember(c, p.member, p.raw, reasonInstanceConflict, quarantined)
	case err != nil && refused(err):
		return false, m.quarantineMember(c, p.member, p.raw, reasonRefused, quarantined)
	case err != nil:
		return false, fmt.Errorf("m6: import %s: %w", ref, err)
	}
	// Said only once the importer accepted the instance: a note that a binding
	// was made would be false for an instance that is quarantined instead.
	for _, n := range p.notes {
		m.report(Entry{Kind: "note", ID: ref.String(), Detail: n})
	}
	if p.copyKey != "" {
		if err := m.cfg.Secrets.ImportSecret(ctx, b, secrets.Write{Name: p.copyKey, Value: secrets.NewValue(copyVal), By: m.by}); err != nil && !errors.Is(err, storage.ErrImportConflict) {
			return false, fmt.Errorf("m6: copy the OpenAI key to %s: %w", p.copyKey, err)
		}
		c.note(OutcomeSecretCopy)
	}
	for _, mv := range moved {
		if mv.unreadable {
			// The marker's reason cannot be the source's (SecretValue answers found
			// false, not why), and the carried record has no bytes to open whatever
			// it was: corrupt (ErrCorrupt, "re-enter it") is the remedy that holds,
			// where key (ErrKeyUnavailable) would send the admin after a key that
			// could not help.
			if err := m.cfg.Secrets.ImportUnreadable(ctx, b, mv.cs.to, unreadableCarried, m.by); err != nil && !errors.Is(err, storage.ErrImportConflict) {
				return false, fmt.Errorf("m6: carry an unreadable credential to %s: %w", mv.cs.to, err)
			}
			if mv.cs.folded {
				m.report(Entry{Kind: "note", ID: ref.String(), Detail: "the credential " + string(mv.cs.from) + " is unreadable and is folded into " + mv.cs.field + " as unreadable: re-enter it"})
			} else {
				m.report(Entry{Kind: "note", ID: ref.String(), Detail: "the credential " + mv.cs.field + " is unreadable under the old name and is carried as unreadable: re-enter it"})
			}
		} else {
			if err := m.cfg.Secrets.ImportSecret(ctx, b, secrets.Write{Name: mv.cs.to, Value: secrets.NewValue(mv.val), By: m.by}); err != nil && !errors.Is(err, storage.ErrImportConflict) {
				return false, fmt.Errorf("m6: carry a credential to %s: %w", mv.cs.to, err)
			}
			c.note(OutcomeSecretCopy)
			if mv.cs.folded {
				m.report(Entry{Kind: "note", ID: ref.String(), Detail: "the credential " + string(mv.cs.from) + " is folded into " + mv.cs.field + " (HEAD read it as this source's key)"})
			} else {
				m.report(Entry{Kind: "note", ID: ref.String(), Detail: "the credential " + mv.cs.field + " is carried to the renamed source's secret name"})
			}
		}
		if mv.cs.folded {
			m.report(Entry{Kind: "note", ID: ref.String(), Detail: "the secret " + string(mv.cs.from) + " stays in the store under its own name and nothing refers to it"})
		} else {
			m.report(Entry{Kind: "note", ID: ref.String(), Detail: "the secret " + string(mv.cs.from) + " under the old ID stays in the store and nothing refers to it"})
		}
	}
	for _, cs := range p.uncarried {
		m.report(Entry{Kind: "note", ID: ref.String(), Detail: "the credential " + cs.field + " is not carried: a secret is already stored under " + string(cs.to) + ", the name M2 gave the credential of the entry whose HEAD id is " + string(ref.Instance) + " (or of none), so neither is bound: re-enter it (" + string(cs.from) + " stays in the store, unreferenced)"})
	}
	for _, dv := range p.droppedValues {
		raw, err := json.Marshal(dv.value)
		if err != nil {
			return false, fmt.Errorf("m6: encode the dropped value %s of %s: %w", dv.path, p.member, err)
		}
		reason := dv.reason
		if reason == "" {
			reason = reasonDroppedValue
		}
		if err := c.quarantine(KeyBlob+"#"+p.member+"."+dv.path, raw, reason); err != nil {
			return false, err
		}
	}
	if p.userinfo != "" {
		name := secretName(ref, "userinfo")
		if err := m.cfg.Secrets.ImportSecret(ctx, b, secrets.Write{Name: name, Value: secrets.NewValue(p.userinfo), By: m.by}); err != nil && !errors.Is(err, storage.ErrImportConflict) {
			return false, fmt.Errorf("m6: move the userinfo of %s: %w", ref, err)
		}
		c.note(OutcomeUserinfo)
	}
	c.note(OutcomeInstance)
	if p.inst.Config.Local {
		c.note(OutcomeLocalGrant)
	}
	return true, nil
}

func destsOf(urls map[string]string) map[string]string {
	d := map[string]string{}
	for f, raw := range urls {
		if o, ok := originOf(raw); ok {
			d[f] = o
		}
	}
	return d
}

// refused reports a validation refusal by one of core's importers: the value is
// bad, the store is fine.
func refused(err error) bool {
	var fe *config.FieldError
	return errors.Is(err, integrations.ErrInvalid) || errors.Is(err, config.ErrInvalid) ||
		errors.Is(err, config.ErrUnknownKey) || errors.As(err, &fe)
}

// quarantineMember quarantines a blob member under the synthetic key
// setting:config_blob#<member> with its raw JSON, once per member.
func (m *Migration) quarantineMember(c *chunk, member string, raw []byte, reason string, done map[string]bool) error {
	if done[member] {
		return nil
	}
	done[member] = true
	return c.quarantine(KeyBlob+"#"+member, raw, reason)
}

// metadataInstance builds metadata/<id> from one metadata_sources entry. When it
// cannot, it returns nil, the member's name and the quarantine reason.
func (m *Migration) metadataInstance(raw json.RawMessage, i int, set secretSet) (p *pending, member, reason string) {
	member = fmt.Sprintf("metadata_sources.%d", i)
	var src headMetadataSource
	if err := json.Unmarshal(raw, &src); err != nil || strings.TrimSpace(src.ID) == "" {
		return nil, member, reasonBlobUndecodable
	}
	id, renamed, ok := instanceID(src.ID)
	if !ok {
		return nil, member, reasonBlobUndecodable
	}
	ref := integrations.Ref{Kind: integrations.KindMetadata, Instance: id}
	adapter := integrations.AdapterID("books." + string(id))
	// The operator key pair belongs to HEAD's exact provider ID only: HEAD's
	// provider switch was exact and case-sensitive (metafetch/service_search.go),
	// so a row whose ID M6 lowers to google-books or hardcover was an inert
	// unknown source at HEAD, and the operator key must never be served beside a
	// base_url HEAD never sent it to.
	p = &pending{member: member, raw: raw, urls: map[string]string{}, operatorPair: !renamed && (id == "google-books" || id == "hardcover")}
	if renamed {
		p.renamedFrom = src.ID
	}
	settings := p.secretRefs(set, ref, src.ID, renamed)
	// Settings the adapter cannot declare make the whole instance misconfigured:
	// fold the credential HEAD sent into the declared field and drop the rest.
	p.foldMetadataCredentials(string(id), renamed, ref, settings)
	if src.BaseURL != "" {
		clean, ok := p.cleanURL("base_url", src.BaseURL)
		if !ok {
			return nil, member, reasonUnprovenURL
		}
		settings["base_url"] = clean
	}
	p.inst = integrations.StoredInstance{Config: integrations.InstanceConfig{
		Ref: ref, Adapter: adapter, Name: src.Name, Enabled: src.Enabled, Priority: src.Priority,
		Settings: settings, Limits: metadataLimits(string(id), src),
	}}
	return p, "", ""
}

// builtinLimits are HEAD's per-provider budgets (internal/metadata/providerhttp
// defaultLimits and fallbackLimits), the anchor a tier multiplies. Copied here;
// TestMetadataLimits_BuiltinTableMatchesProviderhttp pins it.
var builtinLimits = map[string]integrations.Limits{
	"hardcover":    {RPS: 1.0, Burst: 1, MaxRetries: 3, Timeout: 30 * time.Second},
	"audible":      {RPS: 2.0, Burst: 2, MaxRetries: 3, Timeout: 30 * time.Second},
	"audnexus":     {RPS: 2.0, Burst: 2, MaxRetries: 3, Timeout: 30 * time.Second},
	"google-books": {RPS: 3.0, Burst: 3, MaxRetries: 3, Timeout: 30 * time.Second},
	"openlibrary":  {RPS: 3.0, Burst: 3, MaxRetries: 3, Timeout: 30 * time.Second},
	"wikipedia":    {RPS: 2.0, Burst: 2, MaxRetries: 3, Timeout: 30 * time.Second},
	"cover":        {RPS: 4.0, Burst: 4, MaxRetries: 2, Timeout: 60 * time.Second},
}

var fallbackLimits = integrations.Limits{RPS: 2.0, Burst: 2, MaxRetries: 3, Timeout: 30 * time.Second}

// metadataLimits is a source's rate_limit as native Limits (05-metadata M2.7:
// "a source's limits.tier becomes its Limits"), resolved exactly as HEAD's
// effectiveProviderLimits does: the tier multiplies the provider's built-in
// RPS (low 0.5, high 2, anything else 1), burst scales with it, and any explicit
// field wins. nil when the source sets nothing, so the adapter's Meta.Limits
// apply ("else the adapter's Meta.Limits"). Fields HEAD leaves at the built-in
// are written as that built-in, because core reads a zero field as "inherit".
// A positive max_concurrent is carried as Limits.MaxConcurrent; HEAD read zero
// or a negative value as its default of 2, so those are left zero and inherit
// the adapter's 2 (a negative MaxConcurrent would mean "no bound" to core).
func metadataLimits(id string, src headMetadataSource) *integrations.Limits {
	rl := src.RateLimit
	if rl.Tier == "" && rl.RPS == 0 && rl.Burst == 0 && rl.MaxRetries == 0 && rl.TimeoutSeconds == 0 && rl.MaxConcurrent <= 0 {
		return nil
	}
	base, ok := builtinLimits[id]
	if !ok {
		base = fallbackLimits
	}
	mult := 1.0
	switch rl.Tier {
	case "low":
		mult = 0.5
	case "high":
		mult = 2.0
	}
	l := integrations.Limits{RPS: base.RPS * mult, Burst: base.Burst, MaxRetries: base.MaxRetries, Timeout: base.Timeout}
	if mult != 1.0 {
		if scaled := int(math.Round(float64(base.Burst) * mult)); scaled >= 1 {
			l.Burst = scaled
		}
	}
	if rl.RPS > 0 {
		l.RPS = rl.RPS
	}
	if rl.Burst > 0 {
		l.Burst = rl.Burst
	}
	if rl.MaxRetries > 0 {
		l.MaxRetries = rl.MaxRetries
	}
	if rl.TimeoutSeconds > 0 {
		l.Timeout = time.Duration(rl.TimeoutSeconds) * time.Second
	}
	if rl.MaxConcurrent > 0 {
		l.MaxConcurrent = rl.MaxConcurrent
	}
	return &l
}

// aiInstance builds ai/<id> from one ai_endpoints row (05-ai section 10). When it
// cannot, it returns nil, the member's name and the quarantine reason.
func (m *Migration) aiInstance(raw json.RawMessage, i int, set secretSet) (p *pending, member, reason string) {
	member = fmt.Sprintf("ai_endpoints.%d", i)
	var ep headAIEndpoint
	if err := json.Unmarshal(raw, &ep); err != nil || strings.TrimSpace(ep.ID) == "" {
		return nil, member, reasonBlobUndecodable
	}
	id, renamed, ok := instanceID(ep.ID)
	if !ok {
		return nil, member, reasonBlobUndecodable
	}
	adapter, ok := protocolAdapter(ep.Protocol)
	if !ok {
		return nil, member, reasonBlobUndecodable
	}
	ref := integrations.Ref{Kind: integrations.KindAI, Instance: id}
	// A row on the openai ID, exact or renamed, pairs with the operator's OpenAI
	// key only when HEAD sent it that key: poolSecret resolves auth_ref
	// "openai_api_key" and no other name, and a row with no auth_ref got the dummy
	// local key (internal/ai/pool_routing.go apiKeyFor).
	sendsOpenAIKey := ep.AuthRef == "openai_api_key"
	p = &pending{member: member, raw: raw, urls: map[string]string{}, operatorPair: id == instanceOpenAI && sendsOpenAIKey}
	if renamed {
		p.renamedFrom = ep.ID
	}
	settings := p.secretRefs(set, ref, ep.ID, renamed)
	if _, ok := settings["api_key"]; ok && id == instanceOpenAI {
		if sendsOpenAIKey {
			p.usesOpenAIKey = true // the exact openai row keeps the key M2 moved to its name
		} else {
			// HEAD never sent this row the key: with no auth_ref it sent the dummy
			// local key, and an auth_ref no secret answers to made the row uncallable.
			// Binding it would serve a credential HEAD withheld. The key stays in the
			// store, and the group pass says that nothing refers to it.
			delete(settings, "api_key")
		}
	}
	// A whisper process endpoint's URL names no network address: HEAD's launcher
	// never dials it (config.LocalUVEndpointURL "local:uv-openai-whisper" is only
	// a marker, and HEAD's validator accepts any string for the protocol).
	// books.whisper_local declares no url setting, and core refuses a
	// destination-named setting that is no URL with a host, so a row carrying one
	// is refused at Put and serves misconfigured. None is written. The marker
	// loses nothing; any other value is reported and quarantined so it can be
	// recovered (and never printed: it is the operator's text, and unproven).
	if ep.URL != "" {
		if adapter == whisperLocalAdapter {
			if ep.URL != localUVEndpointURL {
				p.dropped = append(p.dropped, "url is not a setting of a local process endpoint (HEAD never dialled it; its value is quarantined)")
				p.droppedValues = append(p.droppedValues, droppedValue{path: "url", value: ep.URL})
			}
		} else {
			clean, ok := p.cleanURL("url", ep.URL)
			if !ok {
				return nil, member, reasonUnprovenURL
			}
			settings["url"] = clean
		}
	}
	settings["concurrency"] = max(ep.Concurrency, 1) // HEAD treats 0 as 1; core rejects 0
	caps, droppedCaps := mapCaps(ep.Capabilities)
	if len(caps) > 0 {
		settings["capabilities"] = caps
	}
	for _, c := range droppedCaps {
		p.dropped = append(p.dropped, "capability tick "+strconv.Quote(c)+" is not a capability HEAD registers (HEAD ignored it in selection)")
	}
	features, droppedFeatures := knownFeatures(ep.Features)
	for _, f := range droppedFeatures {
		p.dropped = append(p.dropped, "feature "+strconv.Quote(f)+" is not one core declares")
	}
	if ep.ChatModel != "" {
		settings["text_model"] = ep.ChatModel
	}
	if ep.EmbedModel != "" {
		settings["embed_model"] = ep.EmbedModel
	}
	// A per-capability model is kept only for a capability whose tick would be:
	// HEAD never selected by one for a capability it does not register.
	cm := map[string]string{}
	for _, k := range slices.Sorted(maps.Keys(ep.CapabilityModels)) {
		if strings.Contains(k, "*") || !headCapabilities[k] {
			p.dropped = append(p.dropped, "capability_models entry "+strconv.Quote(k)+" is not for a capability HEAD registers (its model is quarantined)")
			p.droppedValues = append(p.droppedValues, droppedValue{path: "capability_models." + k, value: ep.CapabilityModels[k]})
			continue
		}
		cm[capabilityID(k)] = ep.CapabilityModels[k]
	}
	if len(cm) > 0 {
		settings["capability_models"] = cm
	}
	if len(ep.Labels) > 0 {
		settings["labels"] = ep.Labels
	}
	if len(features) > 0 {
		settings["features"] = features
	}
	if ep.RequireGPU {
		settings["require_gpu"] = true
	}
	if len(ep.HostRoots) > 0 {
		settings["root_paths"] = ep.HostRoots
	}
	// auth_ref: the native design has none. HEAD sent the OpenAI key to any row
	// whose auth_ref names it, whatever its ID (internal/ai/pool_routing.go
	// poolSecret). The exact openai row keeps the secret M2 moved to its name
	// (secretRefs). A row renamed to openai (OpenAI, OPENAI) takes no refs under
	// its new name (secretRefs), but that name is the very key HEAD sent it, so
	// it is bound here and reported. Any other row gets its own copy. Nothing
	// stands in the way of the bound case: a secret held under the row's HEAD ID
	// (carry, uncarried) needs a name core's grammar allows, and every spelling
	// that renames to openai has an upper-case letter, so none is stored
	// (TestOpenAIRename_NoSecretCanSitUnderARenamedSpelling).
	switch {
	case ep.AuthRef == "openai_api_key" && id == instanceOpenAI && renamed && set[secretOpenAI]:
		settings["api_key"] = secrets.RefTo(secretOpenAI)
		p.usesOpenAIKey = true
		p.notes = append(p.notes, "HEAD's OpenAI key "+string(secretOpenAI)+" is bound to the renamed row, as HEAD sent it that key (auth_ref openai_api_key)")
	case ep.AuthRef == "openai_api_key" && id != instanceOpenAI:
		p.copyKey = secretName(ref, "api_key")
		p.usesOpenAIKey = true
		delete(settings, "api_key")
	}
	// HEAD calls any endpoint with an auth_ref cloud whatever its host
	// (aidispatch/locality.go:43-70); native auto would judge by URL and could
	// let a private-address cloud proxy hold local-only work.
	if ep.AuthRef != "" {
		settings["locality"] = string(ai.LocalityCloud)
	}
	name := ep.Label
	p.inst = integrations.StoredInstance{Config: integrations.InstanceConfig{
		Ref: ref, Adapter: adapter, Name: name, Enabled: ep.Enabled, Priority: ep.Priority, Settings: settings,
	}}
	return p, "", ""
}

// mapCaps maps each tick HEAD registers through the capability-ID map, dropping
// a duplicate the map creates, keeping order. Every other tick (a wildcard, or an
// ID this build of HEAD does not register) is returned in dropped, once each:
// HEAD ignored it in selection, and core's validator would refuse the whole
// endpoint over it once #4804's validateImport runs it on an import
// (headCapabilities says why that dependency, and not grandfathering).
func mapCaps(in []string) (kept, dropped []string) {
	for _, c := range in {
		if strings.Contains(c, "*") || !headCapabilities[c] {
			if !slices.Contains(dropped, c) {
				dropped = append(dropped, c)
			}
			continue
		}
		id := capabilityID(c)
		if !slices.Contains(kept, id) {
			kept = append(kept, id)
		}
	}
	return kept, dropped
}

// knownFeatures splits HEAD's free-string features into those core declares
// and the rest, keeping order and dropping duplicates.
func knownFeatures(in []string) (kept, dropped []string) {
	for _, f := range in {
		switch {
		case knownFeature(f):
			if !slices.Contains(kept, f) {
				kept = append(kept, f)
			}
		case !slices.Contains(dropped, f):
			dropped = append(dropped, f)
		}
	}
	return kept, dropped
}

// delugeInstance builds download/deluge from webURL, the effective Web UI URL
// (the operator's, else the blob's: see groupRun.deluge); nil when there is none
// (the instance would have no destination), and proven false when a credential
// cannot be ruled out of it. stored is the blob's own value, the only part of the
// member that is quarantined if the importer refuses the instance: the operator's
// URL is not the blob's to keep.
func (m *Migration) delugeInstance(webURL, stored string, set secretSet) (*pending, bool) {
	if strings.TrimSpace(webURL) == "" {
		return nil, true
	}
	ref := integrations.Ref{Kind: integrations.KindDownload, Instance: instanceDeluge}
	p := &pending{member: "deluge_web_url", raw: []byte(stored), urls: map[string]string{}, operatorPair: true}
	// The member's raw bytes go to quarantine only on a refusal; the URL may carry
	// userinfo, which is why the step declares the family Sensitive.
	settings := refsFor(set, ref)
	clean, ok := p.cleanURL("url", webURL)
	if !ok {
		return nil, false
	}
	settings["url"] = clean
	p.inst = integrations.StoredInstance{Config: integrations.InstanceConfig{
		Ref: ref, Adapter: "core.deluge", Name: "Deluge", Enabled: true, Settings: settings,
	}}
	return p, true
}

// openAIInstance is the ai/openai row HEAD synthesises from openai_base_url and
// the stored key (05-metadata M1.10 migration table): HEAD's own defaults for the
// URL, priority and concurrency, the batch and vision features, and the key by
// reference. The row stands for HEAD's legacy OpenAI path, which the sites that
// read the scalar key served whenever enable_ai_parsing was on and refused to run
// when it was off (legacyKeyCapabilities), so it is ticked with exactly those
// capabilities and is enabled exactly when aiParsing is. A disabled row keeps its
// ticks: it serves nothing and is never probed, and enabling it restores HEAD's
// behaviour without the admin having to know which capabilities HEAD served.
// proven is false when a credential cannot be ruled out of the URL: the caller
// quarantines the member.
func (m *Migration) openAIInstance(base string, set secretSet, aiParsing bool) (*pending, bool) {
	ref := integrations.Ref{Kind: integrations.KindAI, Instance: instanceOpenAI}
	if strings.TrimSpace(base) == "" {
		base = defaultOpenAIBaseURL
	}
	p := &pending{member: "openai_base_url", raw: []byte(base), urls: map[string]string{}, operatorPair: true}
	clean, ok := p.cleanURL("url", base)
	if !ok {
		return nil, false
	}
	settings := refsFor(set, ref)
	_, p.usesOpenAIKey = settings["api_key"]
	settings["url"] = clean
	settings["concurrency"] = 4
	settings["features"] = []string{"batch_api", "vision"}
	caps, _ := mapCaps(legacyKeyCapabilities)
	settings["capabilities"] = caps
	// HEAD's openai row carries auth_ref openai_api_key, and HEAD's locality
	// heuristic calls any endpoint with an auth_ref cloud (aidispatch/locality.go).
	settings["locality"] = string(ai.LocalityCloud)
	if aiParsing {
		p.notes = append(p.notes, "the synthesised row is ticked for "+strings.Join(caps, ", ")+", the capabilities HEAD's legacy OpenAI path served with enable_ai_parsing on")
	} else {
		p.notes = append(p.notes, "the synthesised row is written disabled: enable_ai_parsing is off, and each site HEAD's legacy OpenAI path served refused to run without it; its ticks ("+strings.Join(caps, ", ")+") are kept for when it is enabled")
	}
	p.inst = integrations.StoredInstance{Config: integrations.InstanceConfig{
		Ref: ref, Adapter: "core.openai_compat", Name: "OpenAI (migrated from openai_api_key)", Enabled: aiParsing, Priority: 20, Settings: settings,
	}}
	return p, true
}

// defaultOpenAIBaseURL is HEAD's config.DefaultOpenAIBaseURL, pinned by a test.
const defaultOpenAIBaseURL = "https://api.openai.com/v1"
