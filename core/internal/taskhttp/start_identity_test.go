// file: core/internal/taskhttp/start_identity_test.go
// version: 0.1.0
// guid: 9e4b1d73-6c28-4a05-b1f9-d3a7058e2c46
// last-edited: 2026-11-28

package taskhttp

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestExecutor_StartRunNeedsTheRequestsPrincipal (F5-18 R1): the route resolves
// its principal and the executor resolves the caller from the same request
// context. A start whose context carries no principal reaches the executor with
// nothing that names a caller and is refused, even when the handler was handed a
// principal that would pass its own pre-check: the executor never trusts a
// permission check made somewhere else.
func TestExecutor_StartRunNeedsTheRequestsPrincipal(t *testing.T) {
	g := realRig(t)
	p := session("lucius", scopeRun)

	// Through the middleware, the principal is in ctx: started.
	if rec := g.do(req{method: "POST", path: "/definitions/" + string(kindSweep) + "/runs", as: p}); rec.Code != http.StatusAccepted {
		t.Fatalf("start with the principal in ctx = %d, want 202\n%s", rec.Code, rec.Body.String())
	}

	// The handler called with the principal as an argument but not in ctx.
	hr := httptest.NewRequest("POST", BasePath+"/definitions/"+string(kindSweep)+"/runs", strings.NewReader(""))
	hr.SetPathValue("kind", string(kindSweep))
	rec := httptest.NewRecorder()
	g.srv.startRun(rec, hr, p)
	wantProblem(t, rec, 403, "tasks.actor_not_permitted")
}
