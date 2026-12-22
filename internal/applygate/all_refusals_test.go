// file: internal/applygate/all_refusals_test.go
// guid: 7629f9e4-5dc7-431c-a130-a70ead4e067a

package applygate

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
)

func TestAllRefusals(t *testing.T) {
	audible := &metafetch.MetadataCandidate{Source: "Audible"}
	google := &metafetch.MetadataCandidate{TranscriptDisagrees: true}
	checks := func(cs ...CheckResult) EvidenceVerdict {
		v := EvidenceVerdict{Checks: cs}
		v.tally()
		return v
	}
	agree := func(name string) CheckResult { return CheckResult{Name: name, Outcome: OutcomeAgree} }
	solid := checks(agree("runtime"), agree("title"), agree("author_evidence"))
	seq := SequenceVerdict{Pass: true}

	for _, tc := range []struct {
		name string
		v    Verdict
		c    *metafetch.MetadataCandidate
		want []string
	}{
		{"allowed", Verdict{Allowed: true, Sequence: seq, Evidence: solid}, audible, nil},
		{"one leg",
			Verdict{Reason: ReasonTranscriptionMismatch, ScoreReason: ReasonTranscriptionMismatch, Score: 1, ScoreFloor: MinScore, Sequence: seq, Evidence: solid},
			audible, []string{ReasonTranscriptionMismatch}},
		{"score hidden behind the transcription",
			Verdict{Reason: ReasonTranscriptionMismatch, ScoreReason: ReasonTranscriptionMismatch, Score: 0.5, ScoreFloor: MinScore, Sequence: seq, Evidence: solid},
			audible, []string{ReasonTranscriptionMismatch, ReasonScoreBelowFloor}},
		{"source hidden behind a stale identity",
			Verdict{Reason: ReasonIdentityStale, Score: 1, ScoreFloor: MinScore, Sequence: seq, Evidence: solid},
			google, []string{ReasonIdentityStale, ReasonReviewOnlySource}},
		{"owner refusal",
			Verdict{Reason: ReasonOwnerManualOnly, Score: 1, ScoreFloor: MinScore, Sequence: seq, Evidence: solid},
			audible, []string{ReasonOwnerManualOnly}},
		{"a block over thin evidence",
			Verdict{Reason: ReasonASINConflict, Score: 1, ScoreFloor: MinScore, Sequence: seq,
				Evidence: checks(agree("title"), CheckResult{Name: "asin", Outcome: OutcomeBlock, Reason: ReasonASINConflict})},
			audible, []string{ReasonASINConflict, ReasonInsufficientEvidence}},
		{"a block over solid evidence",
			Verdict{Reason: ReasonASINConflict, Score: 1, ScoreFloor: MinScore, Sequence: seq,
				Evidence: checks(agree("title"), agree("runtime"), CheckResult{Name: "asin", Outcome: OutcomeBlock, Reason: ReasonASINConflict})},
			audible, []string{ReasonASINConflict}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, tc.v.AllRefusals(tc.c))
		})
	}
}
