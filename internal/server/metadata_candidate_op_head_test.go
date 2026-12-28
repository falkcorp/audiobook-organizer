// file: internal/server/metadata_candidate_op_head_test.go
// guid: 8d3c82cb-8866-4146-bba7-97d8aab0ef59

package server

import (
	"context"
	"encoding/json"
	"fmt"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"time"
)

// RegisterMetadataCandidateFetchOp registers the "metadata.candidate-fetch" v2
// OperationDef.
func (s *Server) RegisterMetadataCandidateFetchOp(reg *headops.Registry) error {
	return reg.RegisterOp(s.candidateFetchDef())
}

// candidateFetchDef is HEAD's definition; its rationale is on fetchNative.
func (s *Server) candidateFetchDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      candidateFetchOpID,
		Timeout: 8 * time.Hour,
		Run:     s.runMetadataCandidateFetchOp,
	}
}

// runMetadataCandidateFetchOp is the Run body of metadata.candidate-fetch. It is
// a named method rather than a closure so the resume test can drive it with a
// recording reporter and a cancelled context.
func (s *Server) runMetadataCandidateFetchOp(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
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
