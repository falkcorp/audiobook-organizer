// file: internal/server/cloudflare_http_client_test.go
// version: 0.1.0
// guid: 6a3e91d7-2c48-4b05-9f1a-d07e5b8c3a42
// last-edited: 2026-11-29

package server

import (
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/config"
)

// cfRecorder answers every Cloudflare request with an API error and keeps the
// paths it saw.
type cfRecorder struct {
	mu    sync.Mutex
	paths []string
}

func (r *cfRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	r.mu.Lock()
	r.paths = append(r.paths, req.Method+" "+req.URL.Host+req.URL.Path)
	r.mu.Unlock()
	return &http.Response{
		StatusCode: http.StatusForbidden, Status: "403 Forbidden", Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header:  http.Header{"Content-Type": {"application/json"}},
		Body:    io.NopCloser(strings.NewReader(`{"success":false,"errors":[{"code":10000}],"result":null}`)),
		Request: req,
	}, nil
}

func (r *cfRecorder) saw(sub string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, p := range r.paths {
		if strings.Contains(p, sub) {
			return true
		}
	}
	return false
}

// WithCloudflareHTTPClient is how a test reaches Cloudflare's API without writing
// http.DefaultTransport (a process-wide write whose restore races the server's
// background revoke). All three clients the server builds (the guest e-mail
// policy, the service-token API, the books policy) must send through it, or a
// test that injects a fake still reaches the real network through the one that
// was missed.
func TestCloudflareHTTPClient_EveryCloudflareClientSendsThroughIt(t *testing.T) {
	const (
		account = "0123456789abcdef0123456789abcdef"
		guests  = "eeeeeeee-1111-2222-3333-ffffffffffff"
		books   = "aaaaaaaa-1111-2222-3333-bbbbbbbbbbbb"
	)
	saved := config.Snapshot()
	t.Cleanup(func() { config.Mutate(func(c *config.Config) { *c = saved }) })
	config.Mutate(func(c *config.Config) {
		c.CFAccountID, c.CFPolicyAPIToken = account, "Fox-policy-token-0902"
		c.CFGuestsPolicyID, c.CFServiceAuthPolicyID = guests, books
	})
	rec := &cfRecorder{}
	srv := &Server{cloudflareHTTP: &http.Client{Transport: rec}}
	before := http.DefaultTransport

	pol, err := srv.guestPolicyClient()
	if err != nil || pol == nil {
		t.Fatalf("guestPolicyClient: %v, %v", pol, err)
	}
	_, _ = pol.RemoveEmail(t.Context(), "selina.kyle@example.test")
	api, bookPol, err := srv.guestTokenClients()
	if err != nil {
		t.Fatalf("guestTokenClients: %v", err)
	}
	_, _ = api.List(t.Context())
	_, _, _ = bookPol.PlanServiceToken(t.Context(), "cccccccc-1111-2222-3333-dddddddddddd")

	for name, want := range map[string]string{
		"the guest e-mail policy": "api.cloudflare.com/client/v4/accounts/" + account + "/access/policies/" + guests,
		"the service-token API":   "api.cloudflare.com/client/v4/accounts/" + account + "/access/service_tokens",
		"the books policy":        "api.cloudflare.com/client/v4/accounts/" + account + "/access/policies/" + books,
	} {
		if !rec.saw(want) {
			t.Errorf("%s did not send through the injected client; the recorder saw %v", name, rec.paths)
		}
	}
	if http.DefaultTransport != before {
		t.Error("http.DefaultTransport changed")
	}
}
