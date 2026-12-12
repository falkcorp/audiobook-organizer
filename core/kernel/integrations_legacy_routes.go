// file: core/kernel/integrations_legacy_routes.go
// guid: 7bc0ba0a-4b2a-4ee9-a14c-228d1dcdaf6d

package kernel

import (
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/falkcorp/mediacore/integrations"
	"github.com/falkcorp/mediacore/internal/integrationhttp"
)

// IntegrationLegacyRoutes names, per integration kind, the application's own
// route that still serves a health or test probe core's integration routes do
// not answer for that kind yet (F7-09 ruling R5, scope A gap G3). The 404 of
// such a probe, and its route documentation, point the client at it.
//
// It is the public mirror of integrationhttp.WithLegacyRoutes, which lives in
// an internal package an application cannot name: app.Options carries the
// application's map, the kernel converts it (options) and hands it to the
// route package when it mounts the routes. Core keeps no route text of its own.
// A kind with no entry, or a probe with an empty Route, answers "core does not
// serve this for kind K yet" and names no route.
//
// Dark: the integration routes are not mounted on a boot until F7-09's flip, so
// no boot reads the value yet; only Validate runs, from app.New.
type IntegrationLegacyRoutes map[integrations.Kind]IntegrationKindLegacy

// IntegrationKindLegacy is one kind's legacy route for each probe.
type IntegrationKindLegacy struct{ Health, Test IntegrationLegacyRoute }

// IntegrationLegacyRoute is one legacy route: the application's words, never
// core's.
type IntegrationLegacyRoute struct {
	// Route is the method and the path as a client writes them
	// ("POST /api/v1/ai/test-connection"); "" names no route.
	Route string
	// Until says what core is waiting for before it serves the probe itself;
	// "" says nothing. It needs a Route.
	Until string
}

// ErrBadLegacyRoute is wrapped by every IntegrationLegacyRoutes.Validate
// failure.
var ErrBadLegacyRoute = errors.New("kernel: invalid integration legacy route")

// Validate reports every entry that cannot be shown to a client: a kind that is
// not one of integrations.Kinds, a Route that is not "<METHOD> /<path>" with a
// standard method, or an Until with no Route.
func (m IntegrationLegacyRoutes) Validate() error {
	var errs []error
	for _, k := range slices.Sorted(maps.Keys(m)) {
		if !k.Valid() {
			errs = append(errs, fmt.Errorf("%w: kind %q is not one of %v", ErrBadLegacyRoute, k, integrations.Kinds()))
			continue
		}
		kl := m[k]
		for _, p := range []struct {
			probe string
			r     IntegrationLegacyRoute
		}{{"health", kl.Health}, {"test", kl.Test}} {
			if err := p.r.validate(); err != nil {
				errs = append(errs, fmt.Errorf("%w: %s %s: %v", ErrBadLegacyRoute, k, p.probe, err))
			}
		}
	}
	return errors.Join(errs...)
}

func (r IntegrationLegacyRoute) validate() error {
	if r.Route == "" {
		if r.Until != "" {
			return errors.New("the until field is set with no route")
		}
		return nil
	}
	method, path, ok := strings.Cut(r.Route, " ")
	switch {
	case !ok || !slices.Contains(legacyMethods(), method):
		return fmt.Errorf("route %q does not start with a method (%s) and one space", r.Route, strings.Join(legacyMethods(), ", "))
	case !strings.HasPrefix(path, "/") || strings.ContainsAny(path, " \t\r\n"):
		return fmt.Errorf("route %q: the path must start with / and hold no space", r.Route)
	}
	return nil
}

// legacyMethods are the methods a legacy probe route may name.
func legacyMethods() []string {
	return []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete}
}

// options is m as the route package's Register options: none for an empty map.
// The route package copies the map it is given.
func (m IntegrationLegacyRoutes) options() []integrationhttp.Option {
	if len(m) == 0 {
		return nil
	}
	cp := make(map[integrations.Kind]integrationhttp.KindLegacy, len(m))
	for k, kl := range m {
		cp[k] = integrationhttp.KindLegacy{
			Health: integrationhttp.LegacyRoute(kl.Health),
			Test:   integrationhttp.LegacyRoute(kl.Test),
		}
	}
	return []integrationhttp.Option{integrationhttp.WithLegacyRoutes(cp)}
}
