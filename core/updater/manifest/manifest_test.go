// file: core/updater/manifest/manifest_test.go
// guid: e8c45487-d843-4a8e-a3cc-fe1308b6a84b

//go:build unix

package manifest_test

// The release-channel source over httptest (05-updater 5U.13 item 8): no
// network. Names are Gotham's: the app is "gotham", its binary "gotham-hq".

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/falkcorp/mediacore/updater"
	"github.com/falkcorp/mediacore/updater/manifest"
)

const (
	testApp    = "gotham"
	testBinary = "gotham-hq"
)

// fakeBinary is an executable that prints one --version-json line.
func fakeBinary(version string) []byte {
	return fmt.Appendf(nil, "#!/bin/sh\nprintf '%%s\\n' '{\"app\":\"%s\",\"version\":\"%s\",\"commit\":\"\",\"ui_build_id\":\"dev\",\"binary_id\":\"b1\"}'\n", testApp, version)
}

func digestOf(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// assetName is the platform asset every fake release publishes.
func assetName(_ updater.Release, goos, goarch string) string {
	return testBinary + "_" + goos + "_" + goarch
}

// feed is a release-channels branch and a release download host in one server.
type feed struct {
	t     *testing.T
	srv   *httptest.Server
	mu    sync.Mutex
	files map[string][]byte // path -> body
	paths []string
}

func newFeed(t *testing.T) *feed {
	f := &feed{t: t, files: map[string][]byte{}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.paths = append(f.paths, r.URL.Path)
		body, ok := f.files[r.URL.Path]
		f.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *feed) set(path string, body []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[path] = body
}

func (f *feed) requested() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.paths...)
}

// doc is a manifest as release-channels.yml writes one.
type doc map[string]any

// publish puts tag's platform binary (body) on the download host and returns
// the manifest of channel ch naming it with digest (the body's own when "").
func (f *feed) publish(ch, tag string, body []byte, digest string) doc {
	name := platformAsset()
	assetPath := "/download/" + tag + "/" + name
	f.set(assetPath, body)
	if digest == "" {
		digest = digestOf(body)
	}
	return doc{
		"schema": 1, "channel": ch, "version": strings.TrimPrefix(tag, "v"), "tag": tag,
		"commit": "8572532455eeab22a81895e3a0f3819b798809c9", "prerelease": ch != "stable",
		"published_at": "2026-12-23T01:46:34Z", "promoted_at": "2026-12-23T02:28:18+00:00",
		"release_url": "https://example.invalid/releases/tag/" + tag,
		"assets": []any{
			map[string]any{"name": "CHANGELOG.md", "size": 5, "sha256": digestOf([]byte("notes")), "url": f.srv.URL + "/download/" + tag + "/CHANGELOG.md"},
			map[string]any{"name": name, "size": len(body), "sha256": digest, "url": f.srv.URL + assetPath},
		},
	}
}

// platformAsset is the asset name the updater looks for on this platform.
func platformAsset() string { return assetName(updater.Release{}, runtime.GOOS, runtime.GOARCH) }

// setManifest serves d as <ch>.json under /channels.
func (f *feed) setManifest(ch string, d doc) {
	b, err := json.Marshal(d)
	if err != nil {
		f.t.Fatal(err)
	}
	f.set("/channels/"+ch+".json", b)
}

func (f *feed) source() updater.Source {
	return manifest.New(f.srv.URL+"/channels/", manifest.AllowInsecureHTTP())
}

// updaterOver is the updater an app would build over src, running v0.223.0.
func updaterOver(t *testing.T, src updater.Source) *updater.Updater {
	t.Helper()
	u, err := updater.New(updater.Options{AppID: testApp, BinaryName: testBinary, Source: src, AssetName: assetName, DefaultMode: updater.ModeCheck},
		updater.Deps{}, updater.WithVersion("v0.223.0"))
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func assertAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s exists (err %v), want it absent", filepath.Base(path), err)
	}
}

func TestManifest_GoodManifest(t *testing.T) {
	f := newFeed(t)
	body := fakeBinary("v0.235.134")
	f.setManifest("nightly", f.publish("nightly", "v0.235.134", body, ""))

	rel, err := f.source().Latest(t.Context(), updater.ChannelNightly)
	if err != nil {
		t.Fatal(err)
	}
	if rel.Version != "0.235.134" || rel.Channel != updater.ChannelNightly || rel.URL != "https://example.invalid/releases/tag/v0.235.134" || rel.PublishedAt.IsZero() {
		t.Errorf("release = %+v", rel)
	}
	if len(rel.Assets) != 2 {
		t.Fatalf("assets = %+v", rel.Assets)
	}
	a := rel.Assets[1]
	if a.Name != platformAsset() || a.Size != int64(len(body)) || a.SHA256 != digestOf(body) || !strings.HasSuffix(a.URL, "/download/v0.235.134/"+a.Name) {
		t.Errorf("platform asset = %+v", a)
	}
	if got := f.requested(); len(got) != 1 || got[0] != "/channels/nightly.json" {
		t.Errorf("requests = %v, want only the nightly manifest", got)
	}

	// The whole path: the updater fetches it, checks the digest and the
	// self-test, and writes it.
	dest := filepath.Join(t.TempDir(), "fetched")
	if err := updaterOver(t, f.source()).FetchRelease(t.Context(), "v0.235.134", dest); err != nil {
		t.Fatalf("fetch of a good release = %v", err)
	}
	if got, _ := os.ReadFile(dest); string(got) != string(body) {
		t.Errorf("fetched %q", got)
	}
}

func TestManifest_DigestMismatchRefused(t *testing.T) {
	f := newFeed(t)
	body := fakeBinary("v0.235.134")
	f.setManifest("stable", f.publish("stable", "v0.235.134", body, digestOf([]byte("the binary that was published"))))
	u := updaterOver(t, f.source())

	st, err := u.Check(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !st.Available || st.Latest != "0.235.134" {
		t.Fatalf("status = %+v", st)
	}
	dest := filepath.Join(t.TempDir(), "fetched")
	if err := u.FetchRelease(t.Context(), "v0.235.134", dest); !errors.Is(err, updater.ErrChecksumMismatch) {
		t.Fatalf("fetch of a body whose digest differs = %v, want ErrChecksumMismatch", err)
	}
	assertAbsent(t, dest)
	assertAbsent(t, dest+".part")
}

func TestManifest_RefusedManifests(t *testing.T) {
	f := newFeed(t)
	body := fakeBinary("v0.235.134")
	for name, mutate := range map[string]func(d doc){
		"unknown schema":      func(d doc) { d["schema"] = 2 },
		"no schema":           func(d doc) { delete(d, "schema") },
		"another channel":     func(d doc) { d["channel"] = "nightly" },
		"tag not a release":   func(d doc) { d["tag"] = "main" },
		"tag with a path":     func(d doc) { d["tag"] = "v1.2.3/../x" },
		"version not the tag": func(d doc) { d["version"] = "0.235.133" },
		"asset without a digest": func(d doc) {
			d["assets"].([]any)[1].(map[string]any)["sha256"] = ""
		},
		"asset with a short digest": func(d doc) {
			d["assets"].([]any)[1].(map[string]any)["sha256"] = "abc"
		},
		"unrelated asset without a digest": func(d doc) {
			delete(d["assets"].([]any)[0].(map[string]any), "sha256")
		},
		"asset over plain http": func(d doc) {
			d["assets"].([]any)[1].(map[string]any)["url"] = "ftp://example.invalid/x"
		},
		"asset named twice": func(d doc) {
			d["assets"] = append(d["assets"].([]any), d["assets"].([]any)[1])
		},
	} {
		t.Run(name, func(t *testing.T) {
			d := f.publish("stable", "v0.235.134", body, "")
			mutate(d)
			f.setManifest("stable", d)
			_, err := f.source().Latest(t.Context(), updater.ChannelStable)
			if !errors.Is(err, manifest.ErrRefused) || errors.Is(err, updater.ErrReleaseNotFound) {
				t.Errorf("Latest = %v, want ErrRefused", err)
			}
			// The check fails (Degraded check_failed); it never offers the release.
			st, err := updaterOver(t, f.source()).Check(t.Context())
			if err == nil || st.Available || st.LastError != "check_failed" {
				t.Errorf("check = %+v, %v; want check_failed", st, err)
			}
		})
	}
	f.set("/channels/stable.json", []byte("not json"))
	if _, err := f.source().Latest(t.Context(), updater.ChannelStable); !errors.Is(err, manifest.ErrRefused) {
		t.Errorf("a body that is not JSON = %v, want ErrRefused", err)
	}
	f.set("/channels/stable.json", []byte(strings.Repeat(" ", 1<<20+1)))
	if _, err := f.source().Latest(t.Context(), updater.ChannelStable); !errors.Is(err, manifest.ErrRefused) {
		t.Errorf("an oversize body = %v, want ErrRefused", err)
	}
}

func TestManifest_NotFoundIsErrReleaseNotFound(t *testing.T) {
	f := newFeed(t)
	src := f.source()
	for _, ch := range []updater.Channel{updater.ChannelStable, updater.ChannelNightly, updater.ChannelBleedingEdge} {
		if _, err := src.Latest(t.Context(), ch); !errors.Is(err, updater.ErrReleaseNotFound) {
			t.Errorf("%s: %v, want ErrReleaseNotFound", ch, err)
		}
	}
	srv5 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(500) }))
	t.Cleanup(srv5.Close)
	if _, err := manifest.New(srv5.URL, manifest.AllowInsecureHTTP()).Latest(t.Context(), updater.ChannelStable); err == nil || errors.Is(err, updater.ErrReleaseNotFound) {
		t.Errorf("a 500 = %v, want a real error", err)
	}
	// No release yet is not a failed check.
	st, err := updaterOver(t, src).Check(t.Context())
	if err != nil || st.Available || st.LastError != "" {
		t.Errorf("check with no manifest = %+v, %v", st, err)
	}
}

func TestManifest_LegacyChannelsReadBleedingEdge(t *testing.T) {
	f := newFeed(t)
	f.setManifest("bleeding-edge", f.publish("bleeding-edge", "v0.235.160", fakeBinary("v0.235.160"), ""))
	for _, ch := range []updater.Channel{updater.ChannelPrerelease, "develop"} {
		rel, err := f.source().Latest(t.Context(), ch)
		if err != nil || rel.Version != "0.235.160" || rel.Channel != updater.ChannelBleedingEdge {
			t.Errorf("%s: %+v, %v", ch, rel, err)
		}
	}
	for _, p := range f.requested() {
		if p != "/channels/bleeding-edge.json" {
			t.Errorf("a legacy channel asked for %s", p)
		}
	}
	before := len(f.requested())
	if _, err := f.source().Latest(t.Context(), "beta"); err == nil || errors.Is(err, updater.ErrReleaseNotFound) {
		t.Errorf("an unknown channel = %v, want a refusal", err)
	}
	if len(f.requested()) != before {
		t.Error("an unknown channel reached the network")
	}
}

// A channel moves between the check and the apply: the apply installs what
// the check offered, with that release's digest.
func TestManifest_ChannelMovesBetweenCheckAndApply(t *testing.T) {
	f := newFeed(t)
	bodyA := fakeBinary("v0.235.159")
	f.setManifest("bleeding-edge", f.publish("bleeding-edge", "v0.235.159", bodyA, ""))
	src := f.source().(updater.TagSource)

	if _, err := src.Latest(t.Context(), updater.ChannelBleedingEdge); err != nil {
		t.Fatal(err)
	}
	f.setManifest("bleeding-edge", f.publish("bleeding-edge", "v0.235.160", fakeBinary("v0.235.160"), ""))

	rel, err := src.Release(t.Context(), "v0.235.159")
	if err != nil || rel.Version != "0.235.159" || rel.Assets[1].SHA256 != digestOf(bodyA) {
		t.Fatalf("Release(A) after the channel moved = %+v, %v", rel, err)
	}

	// Through the updater: its check sees A, the channel moves, the fetch
	// of A still downloads A and checks A's digest.
	f2 := newFeed(t)
	f2.setManifest("stable", f2.publish("stable", "v0.235.159", bodyA, ""))
	u := updaterOver(t, f2.source())
	if st, err := u.Check(t.Context()); err != nil || st.Latest != "0.235.159" {
		t.Fatalf("check = %+v, %v", st, err)
	}
	f2.setManifest("stable", f2.publish("stable", "v0.235.160", fakeBinary("v0.235.160"), ""))
	dest := filepath.Join(t.TempDir(), "fetched")
	if err := u.FetchRelease(t.Context(), "v0.235.159", dest); err != nil {
		t.Fatalf("fetch of the checked release after the channel moved = %v", err)
	}
	if got, _ := os.ReadFile(dest); string(got) != string(bodyA) {
		t.Errorf("fetched %q, want release A", got)
	}
}

func TestManifest_ReleaseByTag(t *testing.T) {
	f := newFeed(t)
	f.setManifest("stable", f.publish("stable", "v0.232.7", fakeBinary("v0.232.7"), ""))
	f.setManifest("nightly", f.publish("nightly", "v0.235.134", fakeBinary("v0.235.134"), ""))
	src := f.source().(updater.TagSource)

	for _, v := range []string{"v0.235.134", "0.235.134"} {
		rel, err := src.Release(t.Context(), v)
		if err != nil || rel.Version != "0.235.134" || rel.Channel != updater.ChannelNightly {
			t.Errorf("Release(%q) = %+v, %v", v, rel, err)
		}
	}
	// A tag at the head of no channel: not found, and nothing but the three
	// manifests was asked.
	if _, err := src.Release(t.Context(), "v0.230.0"); !errors.Is(err, updater.ErrReleaseNotFound) {
		t.Errorf("an old tag = %v, want ErrReleaseNotFound", err)
	}
	for _, p := range f.requested() {
		if !strings.HasPrefix(p, "/channels/") {
			t.Errorf("a tag lookup asked for %s", p)
		}
	}
	before := len(f.requested())
	for _, bad := range []string{"", "latest", "v1.2", "v1.2.3/../x", "v1.2.3?x=1", "https://example.invalid/v1.2.3"} {
		if _, err := src.Release(t.Context(), bad); !errors.Is(err, updater.ErrInvalidVersion) {
			t.Errorf("Release(%q) = %v, want ErrInvalidVersion", bad, err)
		}
	}
	if len(f.requested()) != before {
		t.Error("a malformed tag reached the network")
	}
}

func TestManifest_OpenRefusesAnAssetWithoutDigest(t *testing.T) {
	f := newFeed(t)
	f.set("/download/x", []byte("x"))
	src := f.source()
	for _, sum := range []string{"", "abc", strings.ToUpper(digestOf([]byte("x")))} {
		if _, _, err := src.Open(t.Context(), updater.Asset{Name: "x", URL: f.srv.URL + "/download/x", SHA256: sum}); !errors.Is(err, updater.ErrChecksumMismatch) {
			t.Errorf("Open with sha256 %q = %v, want ErrChecksumMismatch", sum, err)
		}
	}
	if len(f.requested()) != 0 {
		t.Errorf("an asset without a digest was requested: %v", f.requested())
	}
	rc, _, err := src.Open(t.Context(), updater.Asset{Name: "x", URL: f.srv.URL + "/download/x", SHA256: digestOf([]byte("x"))})
	if err != nil {
		t.Fatal(err)
	}
	_ = rc.Close()
}

func TestManifest_BaseURLMustBeHTTPS(t *testing.T) {
	for name, base := range map[string]string{
		"plain http": "http://example.invalid/channels",
		"relative":   "/channels",
		"no scheme":  "example.invalid/channels",
		"with query": "https://example.invalid/channels?x=1",
		"with user":  "https://u:p@example.invalid/channels",
		"empty":      "",
	} {
		if _, err := manifest.New(base).Latest(t.Context(), updater.ChannelStable); err == nil || errors.Is(err, updater.ErrReleaseNotFound) {
			t.Errorf("%s: %v, want a refusal", name, err)
		}
	}
	// A redirect from https to http is refused, as the github source does.
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("{}")) }))
	t.Cleanup(plain.Close)
	secure := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plain.URL+r.URL.Path, http.StatusFound)
	}))
	t.Cleanup(secure.Close)
	src := manifest.New(secure.URL).(updater.Binder).Bind(updater.Env{HTTP: secure.Client()})
	if _, err := src.Latest(t.Context(), updater.ChannelStable); err == nil || !strings.Contains(err.Error(), "only https") {
		t.Errorf("an https to http redirect = %v, want it refused", err)
	}
}
