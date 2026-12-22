// file: internal/applygate/all_refusals.go
// guid: 16445578-d09d-4a4a-837c-c85aeb3ccc7f

package applygate

import (
	"slices"

	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
)

// AllRefusals lists every reason that keeps v from applying c, so a report can
// tell a pair held back by one check from a pair that several would refuse. It
// is empty for an allowed verdict.
//
// It is RefusingReasons plus the reasons an earlier leg hides there: a
// review-only source behind a stale identity, a score below the floor behind a
// transcription mismatch, an owner refusal, and evidence that would still be too
// thin once its blocking checks were gone. Override records keep using
// RefusingReasons, whose text is stored in change history.
//
// One reason stays hidden: a pair refused by the owner's own rule
// (owner_rejected, owner_manual_only) does not say whether its identity is stale
// too.
func (v Verdict) AllRefusals(c *metafetch.MetadataCandidate) []string {
	if v.Allowed {
		return nil
	}
	out := v.RefusingReasons()
	add := func(reason string) {
		if reason != "" && !slices.Contains(out, reason) {
			out = append(out, reason)
		}
	}
	add(v.Reason)
	if ReviewOnlySource(c) {
		add(ReasonReviewOnlySource)
	}
	if v.Score < v.ScoreFloor {
		add(ReasonScoreBelowFloor)
	}
	if !v.Evidence.Pass {
		rest := v.Evidence
		rest.Checks = slices.Clone(rest.Checks)
		for i := range rest.Checks {
			if rest.Checks[i].Outcome == OutcomeBlock {
				rest.Checks[i].Outcome = OutcomeNeutral
			}
		}
		rest.tally()
		add(rest.Reason)
	}
	return out
}
