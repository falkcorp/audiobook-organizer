// file: core/internal/integrationhttp/errors.go
// version: 1.2.1
// guid: e3a9c1d4-52b7-4f06-8a1d-7c40b9e2f635
// last-edited: 2026-12-05

package integrationhttp

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/falkcorp/mediacore/auth"
	"github.com/falkcorp/mediacore/config"
	"github.com/falkcorp/mediacore/httpapi"
	"github.com/falkcorp/mediacore/integrations"
	"github.com/falkcorp/mediacore/rbac"
)

// mapError turns the Registry's sentinels into the statuses 05-metadata M1.5
// fixes (I4), reading the sentinel and never the message. Every Detail is
// fixed text, so no answer carries a value the Registry formatted: its 422
// text can quote a submitted URL (a credential pasted into a URL field would
// come back, and into any log that keeps response bodies), and its schema
// errors quote the offending value. config keeps no message a Validator
// writes for the same reason (05-config). The cause stays on Error.Err of the
// 403, 404, 409 and 503 answers, whose texts name only refs and fields, and
// httpapi never serializes it; a 422 keeps no cause at all, because Error()
// would carry the quoted value to anything that logs it.
//
// An error that is none of these is returned unchanged: httpapi answers it
// 500 and withholds its text.
func mapError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, integrations.ErrForbidden):
		return forbidden(err)
	case errors.Is(err, integrations.ErrNotConfigured):
		return &httpapi.Error{Status: http.StatusNotFound, Code: "not_found", Detail: "no such integration instance", Err: err}
	case errors.Is(err, integrations.ErrFieldLocked):
		return &httpapi.Error{Status: http.StatusConflict, Code: "field_locked",
			Detail: "a field of this instance is set by an operator value and cannot be changed here", Err: err}
	case errors.Is(err, integrations.ErrVersionConflict):
		return &httpapi.Error{Status: http.StatusConflict, Code: "version_conflict",
			Detail: "the instance changed or already exists; read it again and retry", Err: err}
	case errors.Is(err, integrations.ErrDisabled):
		return &httpapi.Error{Status: http.StatusConflict, Code: "integrations_disabled",
			Detail: "outbound integrations are switched off (core.integrations.disabled)", Err: err}
	case errors.Is(err, integrations.ErrUnknownAdapter):
		return &httpapi.Error{Status: http.StatusUnprocessableEntity, Code: "validation_failed",
			Fields: []httpapi.FieldError{httpapi.Field("/body/adapter", "unknown_adapter", "this binary has no such adapter")}}
	case errors.Is(err, integrations.ErrInvalid):
		code, msg := "invalid", "the instance is not valid for its adapter"
		if _, ok := errors.AsType[*config.FieldError](err); ok {
			code, msg = "settings_schema", "the settings do not match the adapter's settings schema"
		}
		return &httpapi.Error{Status: http.StatusUnprocessableEntity, Code: "validation_failed",
			Fields: []httpapi.FieldError{httpapi.Field("/body", code, msg)}}
	case errors.Is(err, integrations.ErrUnavailable), errors.Is(err, integrations.ErrClosed):
		return &httpapi.Error{Status: http.StatusServiceUnavailable, Code: "unavailable",
			Detail: "the integration store or the secrets backend is unavailable; nothing was written", Err: err}
	}
	return err
}

// forbidden is the 403 of a Registry refusal: a caller that lacks
// core:integrations.manage, or that lacks secret rights (core:admin, the admin
// role and an interactive session) for what it asked: setting Local, storing
// or clearing a secret, moving the URL of an instance that holds one, creating
// an instance over the secret records an earlier one left, or deleting an
// instance that holds a secret. cause is the Registry's refusal. The handlers'
// own backstop answers forbiddenFor. The text is fixed.
func forbidden(cause error) error {
	return &httpapi.Error{Status: http.StatusForbidden, Code: "permission_denied",
		Detail: "this needs core:integrations.manage, and setting Local, writing a secret, moving the URL of an instance that holds one or deleting one needs core:admin and the admin role in an interactive session", Err: cause}
}

// unauthenticated is the 401 a route answers when no principal reached it.
// httpapi never passes a nil principal to a non-Public route (stage 13 turns
// it away), so this is a backstop for a mounting mistake, not the check.
func unauthenticated() error {
	return &httpapi.Error{Status: http.StatusUnauthorized, Code: "unauthenticated", Detail: "authentication is required"}
}

// guard is every handler's first line. It is not a permission check: the
// route's Perm is the router's to enforce (05-http-api §4.2 stage 13), and
// the Registry re-checks core:integrations.manage on its own writes. It makes
// a handler fail closed when it was mounted without what it needs: no
// principal (401) or no Registry (503).
func (a *api) guard(p *auth.Principal) error {
	switch {
	case p == nil:
		return unauthenticated()
	case a.reg == nil:
		return httpapi.Unavailable("integrations are not available", 5*time.Second)
	}
	return nil
}

// guardPerm is guard plus a backstop for the per-kind requirement the route
// documents: the principal's checker must satisfy req, and a principal with no
// checker is refused. The handlers pass the requirement their route documents
// (instancePerm for the instance routes, probeReach(kind).req for health and
// test), so the backstop equals that per-kind requirement even when the route
// is mounted with a weaker Perm (the health and test routes always are: their
// Perm is the floor, one value for every kind) and a caller the per-kind rule
// refuses is still turned away. The router's Perm is the first check; the
// routes that answer 404 for a missing instance run this before the lookup, so
// a caller without the permission is turned away before the answer can say
// whether an instance exists.
//
// The check is rbac.RequireRequirement over the checker bound into ctx (stage 12
// binds the principal's own), so a refusal is audited as core.permission.deny and
// counted exactly as stage 13's is (05-rbac, "every 403 is audited"), and it
// names the first scope the caller does not hold. The refusal is the third of the
// three 403 shapes (kindreach.go): code permission_denied, required_permission
// that scope, Detail "this needs <requirement>". A ctx with no checker is
// refused.
func (a *api) guardPerm(ctx context.Context, p *auth.Principal, req rbac.Requirement) error {
	if err := a.guard(p); err != nil {
		return err
	}
	if err := rbac.RequireRequirement(ctx, req); err != nil {
		return forbiddenFor(req, err)
	}
	return nil
}

// forbiddenFor is the 403 of a backstop refusal. cause is RequireRequirement's
// refusal; the scope it names is the first one the caller lacks, and the text
// names the whole requirement, which is route metadata, not request data.
func forbiddenFor(req rbac.Requirement, cause error) error {
	e := httpapi.Forbidden("")
	if d, ok := errors.AsType[*rbac.DeniedError](cause); ok {
		e = httpapi.Forbidden(d.Permission)
	}
	e.Detail = "this needs " + req.String()
	e.Err = cause
	return e
}
