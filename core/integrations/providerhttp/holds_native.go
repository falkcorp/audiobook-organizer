// file: core/integrations/providerhttp/holds_native.go
// version: 1.0.0
// guid: c262d903-994f-4de9-ae06-9d7e83132fdf
// last-edited: 2026-11-11

package providerhttp

import (
	"errors"
	"fmt"
	"strings"

	"github.com/falkcorp/mediacore/tasks"
)

// errNamedProviderUnsupported is the refusal of a run that names a provider: the
// native body releases every hold or none, and has no per-provider filter yet
// (F7-09 (a)). It names no provider and no scope.
var errNamedProviderUnsupported = errors.New("release-holds: the native body cannot release one provider's holds yet (F7-09); no hold was released, and an empty provider releases every hold")

// ReleaseHolds is the NATIVE body of core.integrations.release-holds (05-metadata
// M2.4): it lists every active hold of every scope (quota, auth and rate-limit
// holds alike) as a line of the run's log and, in a Live run, releases each
// through ReleaseHoldIf, so a hold replaced since it was listed is left in
// place (and logged), never released unseen. A Preview run lists and releases nothing. Quota counters
// and breaker state are left as they are.
//
// It has the kind's Run signature, so *Registry satisfies InterimHolds and
// ReleaseHoldsTask(registry) is the native registration. F7-09 switches the
// registration to it and deletes the interface; until then ABO registers its
// own backend and nothing calls this.
func (r *Registry) ReleaseHolds(rc *tasks.RC, p ReleaseHoldsParams) (ReleaseHoldsResult, error) {
	var res ReleaseHoldsResult
	// HEAD's release-holds names an optional provider and releases only that
	// provider's holds. This body has no such filter yet, and releasing every
	// hold for a run that named one would release the others unasked, so a named
	// provider is refused before any hold is read or touched (fail closed). The
	// filter is F7-09 (a): it matches the provider instance Ref only, never a
	// hold's Policy.Scope, and no error or log line may print a scope.
	if strings.TrimSpace(p.Provider) != "" {
		return res, errNamedProviderUnsupported
	}
	var errs []error
	live := rc.Mode() == tasks.ModeLive
	for h := range r.Holds() {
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
