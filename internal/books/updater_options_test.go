// file: internal/books/updater_options_test.go
// guid: d505c336-56b9-4c08-a5f0-a44949a5d73c

//go:build unix

package books

// ABO's side of core's updater, moved from internal/updater (F8-04b 8b-4): the
// options core's updater is built with, the asset a release is asked for
// (owner ruling O-5), and what this app tells the release source about itself.

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"text/template"

	coreupdater "github.com/falkcorp/mediacore/updater"
	"github.com/falkcorp/mediacore/updater/github"
	"github.com/falkcorp/mediacore/updater/manifest"
	"gopkg.in/yaml.v3"
)

// TestABOUpdaterSourceMatchesHEAD pins what this app tells core's updater
// about itself, through the options the kernel is handed (CoreOptions): the
// app ID the self-test holds a release to, the repository the lookups go to,
// the request headers, and the asset the stable channel downloads, which is
// the name a release publishes for this GOOS and GOARCH (O-5). HEAD's gin
// path asked for "audiobook-organizer-<os>-<arch>", which no release carries:
// a release that publishes only that name has no asset for this build.
func TestABOUpdaterSourceMatchesHEAD(t *testing.T) {
	published := ReleasedAsset(coreupdater.Release{}, runtime.GOOS, runtime.GOARCH)
	var mu sync.Mutex
	var seen []*http.Request
	assetName := published
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Clone(context.Background()))
		name := assetName
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/releases/latest") {
			_, _ = fmt.Fprintf(w, `{"tag_name":"v0.224.0","html_url":"https://example.invalid/r","body":"Year One","published_at":"2026-11-01T00:00:00Z","assets":[`+
				`{"name":%q,"browser_download_url":"https://example.invalid/a","size":7}]}`, name)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	o := CoreOptions()
	if o.AppID != "abo" || AppID != "abo" {
		t.Fatalf("AppID = %q, want \"abo\" (books.AppID, what --version-json prints)", o.AppID)
	}
	o.Source = releaseSource(github.BaseURL(srv.URL), github.AllowInsecureHTTP())
	exe := filepath.Join(t.TempDir(), "audiobook-organizer")
	if err := os.WriteFile(exe, []byte("running"), 0o755); err != nil {
		t.Fatal(err)
	}
	u, err := coreupdater.New(o, coreupdater.Deps{Log: slog.New(slog.DiscardHandler)},
		coreupdater.WithVersion("v0.223.0"), coreupdater.WithStateDir(t.TempDir()),
		coreupdater.WithExecutableForTest(func() (string, error) { return exe, nil }))
	if err != nil {
		t.Fatal(err)
	}
	st, err := u.Check(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if st.Latest != "0.224.0" || !st.Available || st.LastError != "" {
		t.Errorf("stable status = %+v, want 0.224.0 available with its asset", st)
	}

	// The same release, publishing only HEAD's name: no asset for this build.
	mu.Lock()
	assetName = "audiobook-organizer-" + runtime.GOOS + "-" + runtime.GOARCH
	mu.Unlock()
	st, err = u.Check(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if st.LastError != "no_asset" {
		t.Errorf("a release with only HEAD's asset name: LastError = %q, want no_asset", st.LastError)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2 {
		t.Fatalf("requests = %d, want 2", len(seen))
	}
	for i, r := range seen {
		if r.URL.Path != "/repos/falkcorp/audiobook-organizer/releases/latest" {
			t.Errorf("request %d path = %q", i, r.URL.Path)
		}
		if got := r.Header.Get("User-Agent"); got != "audiobook-organizer/v0.223.0" {
			t.Errorf("request %d User-Agent = %q", i, got)
		}
		if got := r.Header.Get("Accept"); got != "application/vnd.github.v3+json" {
			t.Errorf("request %d Accept = %q", i, got)
		}
	}
	// The asset names per GOOS and GOARCH of the build matrix.
	for _, c := range []struct{ goos, goarch, want string }{
		{"linux", "amd64", "audiobook-organizer_Linux_x86_64"},
		{"linux", "arm64", "audiobook-organizer_Linux_arm64"},
		{"darwin", "amd64", "audiobook-organizer_Darwin_x86_64"},
		{"darwin", "arm64", "audiobook-organizer_Darwin_arm64"},
	} {
		if got := o.AssetName(coreupdater.Release{}, c.goos, c.goarch); got != c.want {
			t.Errorf("asset(%s, %s) = %q, want %q", c.goos, c.goarch, got, c.want)
		}
	}
}

// TestCoreOptions: what app.Options.Updater carries for this app.
func TestCoreOptions(t *testing.T) {
	o := CoreOptions()
	if o.AppID != AppID || o.BinaryName != "audiobook-organizer" || o.DefaultMode != coreupdater.ModeCheck {
		t.Errorf("CoreOptions = %+v", o)
	}
	if _, ok := o.Source.(coreupdater.TagSource); !ok {
		t.Error("the source cannot look a release up by tag, which `updater fetch-release` and a named apply need")
	}
	if _, ok := o.Source.(coreupdater.Binder); !ok {
		t.Error("the source takes no HTTP client or user agent from the updater")
	}
	if o.AssetName == nil {
		t.Fatal("CoreOptions has no asset namer: the apply would ask for HEAD's name, which no release publishes")
	}
	if got := o.AssetName(coreupdater.Release{}, "linux", "arm64"); got != "audiobook-organizer_Linux_arm64" {
		t.Errorf("the release asset is %q, want audiobook-organizer_Linux_arm64", got)
	}
}

// TestReleasedAssetMatchesGoreleaser renders .goreleaser.yml's own binary
// template for every goos and goarch it builds and holds ReleasedAsset to the
// result, so a rename in the file fails here instead of in an apply.
func TestReleasedAssetMatchesGoreleaser(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", ".goreleaser.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		ProjectName string `yaml:"project_name"`
		Builds      []struct {
			Binary string   `yaml:"binary"`
			Goos   []string `yaml:"goos"`
			Goarch []string `yaml:"goarch"`
		} `yaml:"builds"`
	}
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Builds) != 1 {
		t.Fatalf(".goreleaser.yml has %d builds, this test reads one", len(cfg.Builds))
	}
	b := cfg.Builds[0]
	if len(b.Goos) == 0 || len(b.Goarch) == 0 {
		t.Fatalf("the build matrix is empty: %+v", b)
	}
	// With no project_name goreleaser names the project after the repository.
	project := cfg.ProjectName
	if project == "" {
		project = releaseRepo
	}
	tmpl, err := template.New("binary").Funcs(template.FuncMap{
		"title": func(s string) string { return strings.ToUpper(s[:1]) + s[1:] },
	}).Parse(b.Binary)
	if err != nil {
		t.Fatalf("the binary template: %v", err)
	}
	for _, goos := range b.Goos {
		for _, goarch := range b.Goarch {
			var out strings.Builder
			err := tmpl.Execute(&out, map[string]any{"ProjectName": project, "Os": goos, "Arch": goarch, "Arm": ""})
			if err != nil {
				t.Fatal(err)
			}
			if got := ReleasedAsset(coreupdater.Release{}, goos, goarch); got != out.String() {
				t.Errorf("ReleasedAsset(%s, %s) = %q, .goreleaser.yml publishes %q", goos, goarch, got, out.String())
			}
		}
	}
	// Spot values, so a template and a namer that drift together still show.
	for goos, want := range map[string]string{"linux": "audiobook-organizer_Linux_x86_64", "darwin": "audiobook-organizer_Darwin_x86_64"} {
		if got := ReleasedAsset(coreupdater.Release{}, goos, "amd64"); got != want {
			t.Errorf("ReleasedAsset(%s, amd64) = %q, want %q", goos, got, want)
		}
	}
	if got := ReleasedAsset(coreupdater.Release{}, "linux", "arm64"); got != "audiobook-organizer_Linux_arm64" {
		t.Errorf("ReleasedAsset(linux, arm64) = %q", got)
	}
}

// TestCoreOptions_FindsThePublishedAsset: a release publishing only
// goreleaser's names is fetched with CoreOptions and refused with core's
// RawBinary default (HEAD's name).
func TestCoreOptions_FindsThePublishedAsset(t *testing.T) {
	const tag = "v0.232.0"
	asset := ReleasedAsset(coreupdater.Release{}, runtime.GOOS, runtime.GOARCH)
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' '{\"app\":%q,\"version\":\"0.232.0\",\"commit\":\"\",\"ui_build_id\":\"dev\",\"binary_id\":\"b1\"}'\n", AppID)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/releases/tags/"+tag):
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"tag_name":%q,"html_url":"https://example.invalid/r","body":"The Long Halloween","published_at":"2026-11-01T00:00:00Z","assets":[`+
				`{"name":%q,"browser_download_url":%q,"size":%d}]}`, tag, asset, srv.URL+"/dl/"+asset, len(script))
		case r.URL.Path == "/dl/"+asset:
			_, _ = w.Write([]byte(script))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	build := func(o coreupdater.Options) *coreupdater.Updater {
		o.Source = releaseSource(github.BaseURL(srv.URL), github.AllowInsecureHTTP())
		u, err := coreupdater.New(o, coreupdater.Deps{Log: slog.New(slog.DiscardHandler)}, coreupdater.WithVersion("v0.231.0"))
		if err != nil {
			t.Fatal(err)
		}
		return u
	}

	dest := filepath.Join(t.TempDir(), "fetched")
	if err := build(CoreOptions()).FetchRelease(t.Context(), tag, dest); err != nil {
		t.Fatalf("fetching %s with CoreOptions: %v", tag, err)
	}
	if fi, err := os.Stat(dest); err != nil || fi.Mode().Perm() != 0o755 {
		t.Errorf("fetched file: %v, %v", fi, err)
	}

	other := filepath.Join(t.TempDir(), "fetched")
	headNamed := CoreOptions()
	headNamed.AssetName = nil
	err := build(headNamed).FetchRelease(t.Context(), tag, other)
	if err == nil || !strings.Contains(err.Error(), "audiobook-organizer-"+runtime.GOOS+"-"+runtime.GOARCH) {
		t.Errorf("RawBinary-named fetch = %v, want the HEAD-named asset refused", err)
	}
	if _, statErr := os.Stat(other); statErr == nil {
		t.Error("a refused fetch left a file")
	}
}

// TestReleaseChannelManifestHasThisBuildsAsset: a manifest as
// release-channels.yml really writes it (testdata, a copy of nightly.json from
// the release-channels branch) is read by core's manifest source, and the asset
// this build asks for (ReleasedAsset) is in it with its SHA-256, which the
// updater checks before it runs the download. ABO's default manifest URL
// (releaseChannelsURL) names that branch.
func TestReleaseChannelManifestHasThisBuildsAsset(t *testing.T) {
	if coreDefaults.UpdaterChannelManifestURL != releaseChannelsURL ||
		releaseChannelsURL != "https://raw.githubusercontent.com/falkcorp/audiobook-organizer/release-channels" {
		t.Fatalf("manifest URL default = %q", coreDefaults.UpdaterChannelManifestURL)
	}
	body, err := os.ReadFile(filepath.Join("testdata", "release-channels-nightly.json"))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/release-channels/nightly.json" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	src := manifest.New(srv.URL + "/release-channels").(coreupdater.Binder).Bind(coreupdater.Env{HTTP: srv.Client()})
	rel, err := src.Latest(t.Context(), coreupdater.ChannelNightly)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []struct{ goos, goarch string }{{"linux", "amd64"}, {"linux", "arm64"}, {"darwin", "amd64"}, {"darwin", "arm64"}} {
		want := ReleasedAsset(rel, p.goos, p.goarch)
		found := false
		for _, a := range rel.Assets {
			if a.Name == want {
				found = true
				if len(a.SHA256) != 64 || !strings.HasPrefix(a.URL, "https://") || a.Size <= 0 {
					t.Errorf("%s: %+v", want, a)
				}
			}
		}
		if !found {
			t.Errorf("the nightly manifest has no %s", want)
		}
	}
}
