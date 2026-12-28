// file: internal/server/metadata_candidate_op_head_test.go
// guid: 8d3c82cb-8866-4146-bba7-97d8aab0ef59

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"time"

	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

// RegisterMetadataCandidateFetchOp registers the "metadata.candidate-fetch" v2
// OperationDef.
func (s *Server) RegisterMetadataCandidateFetchOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.candidateFetchDef())
}

// candidateFetchDef is HEAD's definition; its rationale is on fetchNative.
func (s *Server) candidateFetchDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              candidateFetchOpID,
		Liveness:        opsregistry.LivenessManual,
		Plugin:          "metadata",
		DisplayName:     "Fetch Metadata Candidates",
		Description:     "Fetch and cache metadata candidates for a set of audiobooks (rate-limited, parallel). Results are stored as OperationResult rows for review.",
		DefaultPriority: opsregistry.PriorityNormal,
		Cancellable:     true,
		Timeout:         8 * time.Hour,
		// ResumeRestart, not ResumeDrop. Dropping was only ever survivable because
		// resumeInterruptedMetadataFetch re-enqueued the remainder by hand off the
		// v1 interrupted-ops list; with the v1 row gone that hand-rolled path goes
		// with it, and leaving ResumeDrop would mean an 8-hour fetch interrupted by
		// a restart silently never resumes.
		//
		// RESUME AUDIT 2026-09-11 (a): keep ResumeRestart, and back it with a
		// real checkpoint. Run now persists the remaining book ids every
		// candidateFetchCheckpointEvery completions and once more on cancel, as
		// a done-set (workers finish out of order, so a count or a last-id
		// cursor would skip stragglers). resumeRestart overlays that onto the
		// row's params, so the resumed run is handed only the unfinished tail
		// and never re-issues a provider call for a fetched book. The
		// result-row filter below stays as a second, independent guard.
		ResumePolicy:   opsregistry.ResumeRestart,
		ConcurrencyKey: candidateFetchOpID,
		// The author-catalog harvest and the identification driver share
		// Audible's token bucket. NotWhile is one-directional, so each op
		// lists the other.
		DependsOn:    []string{catalogHarvestOpID, identificationAdvanceOpID},
		Permissions:  []auth.Permission{auth.PermLibraryEditMetadata},
		Capabilities: []opsregistry.Capability{opsregistry.CapLibraryRead, opsregistry.CapLibraryWrite, opsregistry.CapNetworkGeneric},
		Run:          s.runMetadataCandidateFetchOp,
	}
}

// runMetadataCandidateFetchOp is the Run body of metadata.candidate-fetch. It is
// a named method rather than a closure so the resume test can drive it with a
// recording reporter and a cancelled context.
func (s *Server) runMetadataCandidateFetchOp(ctx context.Context, rawParams json.RawMessage, reporter opsregistry.Reporter) error {
	var p metadataCandidateFetchOpParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return fmt.Errorf("metadata-candidate-fetch: decode params: %w", err)
		}
	}
	h := headCandidateFetch{s: s}
	return candidateFetchCore(ctx, p, candidateFetchEnv{
		t7Env: t7HeadCheckpointing(t7HeadEnv(reporter, true), reporter), Store: h, Writer: h,
		LogOutcome: func(r CandidateResult) { logCandidateOutcome(reporter, r) },
	})
}

func (h headCandidateFetch) CreateOperationResult(result *database.OperationResult) error {
	if rec := servedResults(h.s); rec != nil {
		return rec.CreateOperationResult(result)
	}
	return nil // the test reads no rows back
}
