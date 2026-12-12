// file: core/integrations/providerhttp/holds_native.go
// guid: c262d903-994f-4de9-ae06-9d7e83132fdf

package providerhttp

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/falkcorp/mediacore/integrations"
	"github.com/falkcorp/mediacore/tasks"
)

// errNoHoldForInstance is the refusal of a run that names an instance with no
// active hold. Like HEAD's maintenance.throttle-reset it is an error, not an
// empty success, so an operator who mistyped the name learns it. It names the
// instance the run asked for and how many other holds are active, never a scope.
var errNoHoldForInstance = errors.New("release-holds: the named instance has no active hold")

// errBadProvider is the refusal of a provider param that names no instance.
var errBadProvider = errors.New("release-holds: params.provider names no integration instance")

// providerRef is the instance a release-holds run's params.provider names:
// "<kind>/<instance>" as an integration Ref prints, or a bare instance ID,
// which names a metadata instance. HEAD's param was a metadata source's ID
// ("audible"), and M6 keeps those IDs as the metadata instances' IDs, so a
// schedule or a person that passed one still names the same holds.
func providerRef(provider string) (integrations.Ref, error) {
	ref := integrations.Ref{Kind: integrations.KindMetadata, Instance: integrations.InstanceID(provider)}
	if kind, id, ok := strings.Cut(provider, "/"); ok {
		ref = integrations.Ref{Kind: integrations.Kind(kind), Instance: integrations.InstanceID(id)}
	}
	if err := ref.Validate(); err != nil {
		return integrations.Ref{}, fmt.Errorf("%w: %v", errBadProvider, err)
	}
	return ref, nil
}

// ReleaseHolds is the NATIVE body of core.integrations.release-holds (05-metadata
// M2.4): it lists every active hold of every scope (quota, auth and rate-limit
// holds alike), or with params.provider only the holds of the gate state that
// instance is keyed by, as a line of the run's log and, in a Live run, releases
// each through ReleaseHoldIf, so a hold replaced since it was listed is left in
// place (and logged), never released unseen. A Preview run lists and releases
// nothing. Quota counters and breaker state are left as they are.
//
// The filter matches the instance's Ref through the scope its gate state is
// keyed by (scopeOf), never a hold's Policy.Scope text, and no error or log line
// prints a scope (F7-09 ruling R6). A named instance with no active hold is an
// error, as HEAD's was.
func (r *Registry) ReleaseHolds(rc *tasks.RC, p ReleaseHoldsParams) (ReleaseHoldsResult, error) {
	var res ReleaseHoldsResult
	holds := slices.Collect(r.Holds())
	if name := strings.TrimSpace(p.Provider); name != "" {
		ref, err := providerRef(name)
		if err != nil {
			return res, err
		}
		scope := r.scopeOf(ref)
		match := slices.DeleteFunc(slices.Clone(holds), func(h integrations.Hold) bool { return h.Scope != scope })
		if len(match) == 0 {
			return res, fmt.Errorf("%w: %s (%d other holds active)", errNoHoldForInstance, ref, len(holds))
		}
		holds = match
	}
	var errs []error
	live := rc.Mode() == tasks.ModeLive
	for _, h := range holds {
		res.Listed++
		rc.Log().Info("provider hold", append(r.scopeAttrs(h.Scope),
			"class", h.Class.String(), "until", h.Until, "reason", logDetail(h.Detail), "live", live)...)
		if !live {
			continue
		}
		if err := rc.Context().Err(); err != nil {
			errs = append(errs, err)
			break
		}
		if err := r.ReleaseHoldIf(rc.Context(), h); err != nil {
			if errors.Is(err, ErrHoldChanged) {
				rc.Log().Info("provider hold was replaced since it was listed; left in place", r.scopeAttrs(h.Scope)...)
				continue
			}
			errs = append(errs, fmt.Errorf("release a %s hold: %w", h.Class, err))
			continue
		}
		res.Released++
	}
	return res, errors.Join(errs...)
}
