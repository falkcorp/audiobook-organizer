// file: core/internal/integrationhttp/secret_rights_test.go
// version: 0.1.0
// guid: 5e8b1c3a-7a4d-4f6e-8d21-0c9a3b6e4f17
// last-edited: 2026-11-28

package integrationhttp

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/falkcorp/mediacore/httpapi"
	"github.com/falkcorp/mediacore/integrations"
)

// TestForbidden_DetailNamesTheRealRule: the 403's text states the rule the
// Registry enforces. A custom role holding core:admin has the permission and
// is still refused, so the text must name the admin role as well, or it
// tells that caller to ask for what it already holds.
func TestForbidden_DetailNamesTheRealRule(t *testing.T) {
	he, ok := errors.AsType[*httpapi.Error](forbidden(nil))
	if !ok {
		t.Fatal("forbidden is no *httpapi.Error")
	}
	for _, want := range []string{"core:integrations.manage", "core:admin", "the admin role", "interactive session", "deleting one", "writing a secret"} {
		if !strings.Contains(he.Detail, want) {
			t.Errorf("Detail %q lacks %q", he.Detail, want)
		}
	}
}

// TestIntegrationHTTP_DeleteRefusedWhileSecretHeld: DELETE of an instance that
// holds a stored secret is 403 for a manager (the Registry's secret rule), the
// instance and its secret survive, and the interactive admin deletes it.
func TestIntegrationHTTP_DeleteRefusedWhileSecretHeld(t *testing.T) {
	e := newEnv(t)
	e.create(t, adminCtx(), kindNotify, signalBody(roofID, "http://192.0.2.20/", "alfred-1"))
	ir := instanceReq{Kind: kindNotify, ID: roofID}
	mgr := managerCtx()
	_, err := e.api.deleteInstance(mgr, in(mgr, ir))
	wantStatus(t, err, http.StatusForbidden, "permission_denied")
	if _, ok := e.reg.Config(integrations.Ref{Kind: integrations.KindNotify, Instance: roofID}); !ok {
		t.Fatal("the refused delete removed the instance")
	}
	if got := e.secretValue(t, kindNotify, string(roofID), "password"); got != "alfred-1" {
		t.Errorf("the refused delete changed the secret record: %q", got)
	}
	adm := adminCtx()
	if _, err := e.api.deleteInstance(adm, in(adm, ir)); err != nil {
		t.Fatalf("the interactive admin's delete: %v", err)
	}
}
