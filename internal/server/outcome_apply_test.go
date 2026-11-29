// file: internal/server/outcome_apply_test.go
// version: 1.0.1
// guid: 5a9c1e37-2b64-4d80-8f13-c7e0b4a62d95
// last-edited: 2026-11-29

package server

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/applygate"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/outcomes"
	maintenanceplugin "github.com/falkcorp/audiobook-organizer/internal/plugins/maintenance"
)

func TestApplyOutcomeEntry(t *testing.T) {
	cases := []struct {
		name   string
		out    applyOutcome
		ok     bool
		result outcomes.Result
		reason outcomes.Reason
		detail string
	}{
		{"applied", applyOutcome{Applied: true}, true, outcomes.ResultOK, "", ""},
		{"gate keeps its leg in the detail", applyOutcome{Reason: applySkipGateBlocked, Gate: &applygate.Verdict{Reason: applygate.ReasonScoreBelowFloor}},
			true, outcomes.ResultFailed, outcomes.ReasonGateRefused, applygate.ReasonScoreBelowFloor},
		{"apply error carries the error", applyOutcome{Reason: applySkipApplyFailed, Err: errors.New("db busy")},
			true, outcomes.ResultFailed, outcomes.ReasonApplyError, "apply_failed: db busy"},
		{"stale", applyOutcome{Reason: applySkipStaleCandidate}, true, outcomes.ResultFailed, outcomes.ReasonCandidateStale, ""},
		{"owner rejected", applyOutcome{Reason: applySkipMarkedNoMatch}, true, outcomes.ResultFailed, outcomes.ReasonOwnerRejected, ""},
		{"retired", applyOutcome{Reason: applySkipBookRetired}, true, outcomes.ResultFailed, outcomes.ReasonBookRetired, ""},
		{"rename known to fail", applyOutcome{Reason: applySkipFileWorkWouldFail}, true, outcomes.ResultFailed, outcomes.ReasonRenameBlocks, ""},
		{"no candidates is a search matter", applyOutcome{Reason: applySkipNoCachedCandidates}, false, "", "", ""},
		{"already applied is nothing", applyOutcome{Reason: applySkipAlreadyApplied}, false, "", "", ""},
		{"missing book is nothing", applyOutcome{Reason: applySkipBookNotFound}, false, "", "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e, ok := applyOutcomeEntry("b1", c.out)
			require.Equal(t, c.ok, ok)
			if !ok {
				return
			}
			assert.Equal(t, outcomes.StageCandidateApply, e.Stage)
			assert.Equal(t, c.result, e.Result)
			assert.Equal(t, c.reason, e.Reason)
			assert.Equal(t, c.detail, e.Detail)
		})
	}
}

type opRecorder struct{ got []outcomes.Entry }

func (r *opRecorder) Record(_ context.Context, e outcomes.Entry) error {
	r.got = append(r.got, e)
	return nil
}

// A batch apply's ledger entry carries the id of the operation that ran it, and
// the same stamped context reaches the apply's file work (tag_write, rename).
func TestHeadBatchApplyRun_ApplyStampsTheOpID(t *testing.T) {
	books, cand := ownerReviewFixture()
	rec := &opRecorder{}
	run := &headBatchApplyRun{
		svc:      &fakeApplySvc{candidates: candidateJSON(t, cand), applyErr: errors.New("db busy")},
		books:    books,
		outcomes: rec,
	}
	ctx := maintenanceplugin.WithOpID(context.Background(), "op-robin")
	out := run.Apply(ctx, "b1", batchApplyArgs{Timings: metafetch.NewApplyPhaseTimings(), Pin: rowPin(cand)})
	require.Equal(t, applySkipApplyFailed, out.Reason)
	require.Len(t, rec.got, 1)
	assert.Equal(t, "op-robin", rec.got[0].OpID)
	assert.Equal(t, outcomes.StageCandidateApply, rec.got[0].Stage)
}
