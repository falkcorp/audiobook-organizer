// file: internal/server/diagnostics_export_start_test.go
// version: 1.1.2
// guid: dc0c0ef5-7f71-4b17-a738-f09827298455
// last-edited: 2026-12-07

package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	coreauth "github.com/falkcorp/mediacore/auth"

	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

func jsonPost(path, body string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	return req
}

// TestDiagnosticsExportStartPrecondition_NamesWhyItRefuses: the precondition
// refuses a start that stamps no actor in both of its shapes, naming core's auth
// being disabled only when that is the reason, and allows one that stamps an
// account. Off core identity there is no refusal (HEAD's export runs with auth
// off).
func TestDiagnosticsExportStartPrecondition_NamesWhyItRefuses(t *testing.T) {
	w := newSiteWorld(t, false, true, "settings.manage")
	pre := w.core.diagnosticsStartPrecondition()
	require.NotNil(t, pre)
	reason := func(err error) string {
		var refused *opsregistry.StartRefusedError
		require.ErrorAs(t, err, &refused)
		return refused.Reason
	}

	off, offC := adoptPrincipal(coreauth.MethodAuthDisabled, nil)
	assert.Contains(t, reason(pre(w.ctxOf(true, nil, off, offC), opsregistry.EnqueueOptions{})), "core authentication is disabled")

	assert.NoError(t, pre(w.ctxOf(true, nil, off, offC), opsregistry.EnqueueOptions{ActorUserID: w.bruce.ID}),
		"a start that stamps an account was refused")

	anon := reason(pre(w.ctxOf(true, nil, nil, nil), opsregistry.EnqueueOptions{}))
	assert.NotContains(t, anon, "core authentication is disabled", "an unauthenticated request was told core's auth is off")

	headPre := w.head.diagnosticsStartPrecondition()
	require.NotNil(t, headPre, "the precondition is always wired; it reads the identity when asked")
	assert.NoError(t, headPre(context.Background(), opsregistry.EnqueueOptions{}), "HEAD's export start is unchanged")
}
