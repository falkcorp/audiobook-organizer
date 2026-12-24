// file: core/updater/manifest/manifest.go
// guid: 2deb0ac0-bf92-497a-9c64-a43efd4b825a

// Package manifest is the release-channel source of the core updater
// (05-updater 5U.13 item 8): one JSON manifest per channel under a base URL,
// <base>/bleeding-edge.json, <base>/nightly.json and <base>/stable.json, each
// naming the channel's release, its tag and every asset with its size, URL and
// SHA-256. The base URL is configuration (core.updater.channel_manifest_url),
// so core names no repository or host.
//
// The digest is mandatory. A manifest is refused whole unless every asset
// carries a 64-hex sha256 and an https URL, each Asset this source returns
// carries that digest (updater.Asset.SHA256, which the updater's download
// checks before anything runs the file), and Open refuses an asset without
// one.
package manifest

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/mod/semver"

	"github.com/falkcorp/mediacore/updater"
	"github.com/falkcorp/mediacore/updater/internal/httpguard"
)

// Schema is the one manifest schema this source reads; a manifest with any
// other is refused.
const Schema = 1

// maxManifestBody bounds one manifest. Today's are about 3 KiB.
const maxManifestBody = 1 << 20

// rememberedReleases bounds the releases one source keeps for a later lookup
// by tag (Release). A check runs hourly by default and bleeding-edge moves on
// every merge, so this holds about a day of them.
const rememberedReleases = 64

// ErrRefused is the error a manifest that cannot be trusted whole wraps: an
// unknown schema, a channel other than the one asked for, a tag that is not a
// release tag or disagrees with the version, an asset with no valid digest or
// no https URL, two assets of one name.
var ErrRefused = errors.New("channel manifest refused")

type config struct{ allowHTTP bool }

// Option configures New.
type Option func(*config)

// AllowInsecureHTTP lets the source use http URLs: the base URL, an asset URL
// and a redirect target. It exists for tests against a local server; no
// configuration reaches it.
func AllowInsecureHTTP() Option { return func(c *config) { c.allowHTTP = true } }

// source implements updater.Source, updater.TagSource and updater.Binder.
type source struct {
	base   string
	cfg    config
	cfgErr error
	env    updater.Env
	client *http.Client
	seen   *memory
}

var (
	_ updater.Source    = (*source)(nil)
	_ updater.TagSource = (*source)(nil)
	_ updater.Binder    = (*source)(nil)
)

// New returns a Source over the channel manifests under baseURL. A malformed
// baseURL (not absolute https, or carrying a query, fragment or user) is
// reported by the source's first call, not here, as github.New does.
func New(baseURL string, opts ...Option) updater.Source {
	var c config
	for _, o := range opts {
		o(&c)
	}
	s := &source{base: strings.TrimRight(strings.TrimSpace(baseURL), "/"), cfg: c, client: httpguard.DefaultClient(), seen: newMemory()}
	u, err := url.Parse(s.base)
	if err != nil || !httpguard.SchemeOK(u.Scheme, c.allowHTTP) || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		s.cfgErr = errors.New("manifest source: the base URL must be an absolute https URL with no query, fragment or user")
	}
	return s
}

// Bind implements updater.Binder: a source over the same base URL that sends
// through env's HTTP client with env's user agent, with its own memory of the
// releases it read.
func (s *source) Bind(env updater.Env) updater.Source {
	return &source{base: s.base, cfg: s.cfg, cfgErr: s.cfgErr, env: env, client: s.client, seen: newMemory()}
}

func (s *source) httpClient() *http.Client {
	c := s.client
	if s.env.HTTP != nil {
		c = s.env.HTTP
	}
	return httpguard.Guarded(c, s.cfg.allowHTTP)
}

func (s *source) request(ctx context.Context, target, accept string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Accept", accept)
	if s.env.UserAgent != "" {
		req.Header.Set("User-Agent", s.env.UserAgent)
	}
	return req, nil
}

// document is one channel manifest as release-channels.yml writes it.
type document struct {
	Schema      int    `json:"schema"`
	Channel     string `json:"channel"`
	Version     string `json:"version"`
	Tag         string `json:"tag"`
	Commit      string `json:"commit"`
	Prerelease  bool   `json:"prerelease"`
	PublishedAt string `json:"published_at"`
	PromotedAt  string `json:"promoted_at"`
	ReleaseURL  string `json:"release_url"`
	Assets      []struct {
		Name   string `json:"name"`
		Size   int64  `json:"size"`
		SHA256 string `json:"sha256"`
		URL    string `json:"url"`
	} `json:"assets"`
}

// releaseTag is the only shape a manifest's tag may have: "v", three numeric
// parts, optional pre-release and build parts (the updater's own rule).
func releaseTag() *regexp.Regexp {
	return regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?(\+[0-9A-Za-z.-]+)?$`)
}

// digest is the only shape an asset's sha256 may have.
func digest() *regexp.Regexp { return regexp.MustCompile(`^[0-9a-f]{64}$`) }

func refused(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrRefused, fmt.Sprintf(format, args...))
}

// release checks d as the manifest of channel ch and returns it as the
// updater's Release.
func (s *source) release(d document, ch updater.Channel) (updater.Release, error) {
	switch {
	case d.Schema != Schema:
		return updater.Release{}, refused("schema %d, this build reads %d", d.Schema, Schema)
	case d.Channel != string(ch):
		return updater.Release{}, refused("the %s manifest names channel %q", ch, d.Channel)
	case !releaseTag().MatchString(d.Tag) || !semver.IsValid(d.Tag) || strings.Contains(d.Tag, ".."):
		return updater.Release{}, refused("%q is not a release tag", d.Tag)
	case d.Version != strings.TrimPrefix(d.Tag, "v"):
		return updater.Release{}, refused("version %q is not tag %s's", d.Version, d.Tag)
	}
	out := updater.Release{Version: strings.TrimPrefix(d.Tag, "v"), Channel: ch, URL: d.ReleaseURL}
	if d.PublishedAt != "" {
		// Informational: a malformed time leaves it zero rather than refusing
		// the release, as the github source does.
		if t, err := time.Parse(time.RFC3339, d.PublishedAt); err == nil {
			out.PublishedAt = t
		}
	}
	names := make(map[string]bool, len(d.Assets))
	for _, a := range d.Assets {
		switch {
		case a.Name == "":
			return updater.Release{}, refused("an asset of %s has no name", d.Tag)
		case names[a.Name]:
			return updater.Release{}, refused("%s names asset %q twice", d.Tag, a.Name)
		case !digest().MatchString(a.SHA256):
			return updater.Release{}, refused("asset %q of %s has no valid sha256", a.Name, d.Tag)
		case a.Size < 0:
			return updater.Release{}, refused("asset %q of %s has a negative size", a.Name, d.Tag)
		case !s.urlOK(a.URL):
			return updater.Release{}, refused("asset %q of %s has no absolute https URL", a.Name, d.Tag)
		}
		names[a.Name] = true
		out.Assets = append(out.Assets, updater.Asset{Name: a.Name, URL: a.URL, Size: a.Size, SHA256: a.SHA256})
	}
	return out, nil
}

func (s *source) urlOK(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && httpguard.SchemeOK(u.Scheme, s.cfg.allowHTTP) && u.Host != "" && u.User == nil
}

// Latest implements updater.Source: the release <base>/<ch>.json names. A
// legacy channel name ("prerelease", "develop") reads bleeding-edge.json
// (updater.ParseChannel); any other text is refused before a request. A 404 is
// updater.ErrReleaseNotFound (no release on the channel yet).
func (s *source) Latest(ctx context.Context, ch updater.Channel) (updater.Release, error) {
	if s.cfgErr != nil {
		return updater.Release{}, s.cfgErr
	}
	ch, _, ok := updater.ParseChannel(string(ch))
	if !ok {
		return updater.Release{}, errors.New("manifest source: unknown release channel")
	}
	req, err := s.request(ctx, s.base+"/"+string(ch)+".json", "application/json")
	if err != nil {
		return updater.Release{}, err
	}
	resp, err := s.httpClient().Do(req)
	if err != nil {
		return updater.Release{}, fmt.Errorf("failed to check for updates: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return updater.Release{}, updater.ErrReleaseNotFound
	case resp.StatusCode != http.StatusOK:
		return updater.Release{}, fmt.Errorf("the %s manifest answered status %d", ch, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxManifestBody+1))
	if err != nil {
		return updater.Release{}, fmt.Errorf("failed to read the %s manifest: %w", ch, err)
	}
	if len(body) > maxManifestBody {
		return updater.Release{}, refused("the %s manifest is larger than %d bytes", ch, maxManifestBody)
	}
	var d document
	if err := json.Unmarshal(body, &d); err != nil {
		return updater.Release{}, refused("the %s manifest is not JSON: %v", ch, err)
	}
	rel, err := s.release(d, ch)
	if err != nil {
		return updater.Release{}, err
	}
	s.seen.put(rel)
	return rel, nil
}

// lookupOrder is the order Release reads the channels in when the tag is not
// one this source already returned.
func lookupOrder() []updater.Channel {
	return []updater.Channel{updater.ChannelStable, updater.ChannelNightly, updater.ChannelBleedingEdge}
}

// Release implements updater.TagSource: the release tagged version, with its
// digests. A channel moves between a check and the apply of what it offered
// (bleeding-edge moves on every merge), so a release this source returned from
// Latest is answered from memory; otherwise the three channel heads are read.
// A tag in neither is updater.ErrReleaseNotFound: no other feed is asked, since
// none carries the digest.
func (s *source) Release(ctx context.Context, version string) (updater.Release, error) {
	if s.cfgErr != nil {
		return updater.Release{}, s.cfgErr
	}
	tag := strings.TrimSpace(version)
	if !strings.HasPrefix(tag, "v") {
		tag = "v" + tag
	}
	if !releaseTag().MatchString(tag) || !semver.IsValid(tag) || strings.Contains(tag, "..") {
		return updater.Release{}, updater.ErrInvalidVersion
	}
	if rel, ok := s.seen.get(tag); ok {
		return rel, nil
	}
	var errs []error
	for _, ch := range lookupOrder() {
		rel, err := s.Latest(ctx, ch)
		switch {
		case errors.Is(err, updater.ErrReleaseNotFound):
		case err != nil:
			errs = append(errs, err)
		case "v"+rel.Version == tag:
			return rel, nil
		}
	}
	if len(errs) > 0 {
		return updater.Release{}, fmt.Errorf("release %s: %w", tag, errors.Join(errs...))
	}
	return updater.Release{}, fmt.Errorf("%w: %s is at the head of no channel", updater.ErrReleaseNotFound, tag)
}

// Open implements updater.Source: it streams one asset. An asset with no
// valid SHA-256 is refused before any request: this source vouches for every
// file it serves, and the updater's download checks the digest. The caller
// closes the body.
func (s *source) Open(ctx context.Context, a updater.Asset) (io.ReadCloser, int64, error) {
	if s.cfgErr != nil {
		return nil, -1, s.cfgErr
	}
	if !digest().MatchString(a.SHA256) {
		return nil, -1, fmt.Errorf("%w: the manifest source opens only an asset with a published SHA-256", updater.ErrChecksumMismatch)
	}
	if !s.urlOK(a.URL) {
		return nil, -1, errors.New("the asset URL is not an absolute https URL")
	}
	req, err := s.request(ctx, a.URL, "application/octet-stream")
	if err != nil {
		return nil, -1, err
	}
	resp, err := s.httpClient().Do(req)
	if err != nil {
		return nil, -1, fmt.Errorf("failed to download update: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, -1, fmt.Errorf("download returned status %d", resp.StatusCode)
	}
	return resp.Body, resp.ContentLength, nil
}

// memory is the releases a source returned, by tag, oldest first out.
type memory struct {
	mu    sync.Mutex
	byTag map[string]updater.Release
	order []string
}

func newMemory() *memory { return &memory{byTag: map[string]updater.Release{}} }

func (m *memory) put(rel updater.Release) {
	tag := "v" + rel.Version
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.byTag[tag]; !ok {
		m.order = append(m.order, tag)
	}
	m.byTag[tag] = rel
	for len(m.order) > rememberedReleases {
		delete(m.byTag, m.order[0])
		m.order = m.order[1:]
	}
}

func (m *memory) get(tag string) (updater.Release, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rel, ok := m.byTag[tag]
	return rel, ok
}
