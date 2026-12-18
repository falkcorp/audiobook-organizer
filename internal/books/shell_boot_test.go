// file: internal/books/shell_boot_test.go
// guid: d501bfe7-f50f-48a0-88de-06cd6f98f5ae

package books

import (
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/mediacore/app"
	"github.com/falkcorp/mediacore/ui"
	"github.com/stretchr/testify/require"
	"net/http"
	"strings"
	"testing"
	"testing/fstest"
)

func bootShellFixture(t *testing.T, gate bool) *composed {
	t.Helper()
	if gate {
		t.Setenv("ABO_CORE_HTTP_BASIC_GATE_ENABLED", "true")
	}
	return bootComposedWith(t, false, "", func(c *config.Config) { c.BasicAuthEnabled = gate }, nil, func(opts *app.Options) {
		opts.UI = ui.MustFromFS(fstest.MapFS{"index.html": {Data: []byte(`<!doctype html><html><head><meta name="mediacore-app" content="abo"><meta name="mediacore-build" content="shelltest-1767225600"><meta name="mediacore-theme" content="abo.shell.themeMode dark"></head><body>shell-fixture</body></html>`)}, "assets/app.js": {Data: []byte("1")}}, ".")
	})
}

func TestABOManifestBootsWithShell(t *testing.T) {
	c := bootShellFixture(t, false)
	for _, path := range []string{"/books/library", "/login"} {
		w := c.serve(http.MethodGet, path, nil)
		require.Equal(t, 200, w.Code, path)
		require.Contains(t, w.Body.String(), "shell-fixture", path)
	}
}

func TestBasicGate_SPAOptionsExemptAssets(t *testing.T) {
	c := bootShellFixture(t, true)
	for _, path := range []string{"/assets/app.js", "/assets/font.bin", "/favicon.ico", "/app.js", "/app.css", "/cover.png", "/logo.svg", "/font.woff2", "/books/library", "/private.json", "/private.js.map", "/assets-other/font.bin"} {
		w := c.serve(http.MethodGet, path, nil)
		challenged := w.Code == http.StatusUnauthorized && strings.HasPrefix(w.Header().Get("WWW-Authenticate"), "Basic realm=")
		require.Equal(t, !ui.BasicExemptAssets(path), challenged, path)
	}
}
