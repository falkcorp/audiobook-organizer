// file: internal/server/identification_advance_op_head_test.go
// guid: 34580d25-f331-42cb-82b3-ba8682cee6e1
//
// Registers identification.advance (spec 02 PR 14): the v2 ADAPTER around
// the v3-shaped driver body in internal/identification.

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/identification"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

// runIdentificationAdvance is HEAD's seam over identificationAdvanceRun: the
// driver on the registry's pool.
func runIdentificationAdvance(ctx context.Context, reporter opsregistry.Reporter, adv identification.Advance, tally *identification.Tally) error {
	return identificationAdvanceRun(ctx, identAdvanceEnv{
		t7Env: t7HeadEnv(reporter, true),
		Pool:  func(int) t7ItemsFunc { return t7HeadItems(reporter) },
	}, adv, tally)
}

// RegisterIdentificationAdvanceOp registers identification.advance.
func (s *Server) RegisterIdentificationAdvanceOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.identificationAdvanceDef())
}

// identificationAdvanceParams: dry_run defaults to TRUE (owner rule
// 2026-09-25: every writing op previews unless told otherwise). The dry run
// counts the dirty set and asks no provider; the scheduled tick sends
// dry_run=false.
type identificationAdvanceParams struct {
	DryRun      *bool `json:"dry_run,omitempty"`
	DryRunCamel *bool `json:"dryRun,omitempty"`
}

// identificationAdvanceDef is HEAD's definition; its rationale is on identificationAdvanceNative.
func (s *Server) identificationAdvanceDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:          identificationAdvanceOpID,
		Preview:     opsregistry.PreviewSpec{Params: identificationAdvanceParams{}},
		Liveness:    opsregistry.LivenessRunItems,
		Plugin:      "metadata",
		DisplayName: "Advance Book Identification",
		Description: "Drains the identification dirty set: each book a writer marked (a scan that changed its title or author, a new primary book, a merge, a retitle, a catalog harvest for its author) is run once through the candidate search and scoring, answered from the caches when its question has not changed. Fetch only: never applies a candidate. Dry run by default: counts the marked books.",
		// Low: the driver is continuous background work; anything a person
		// started goes first.
		DefaultPriority: opsregistry.PriorityLow,
		Cancellable:     true,
		Timeout:         8 * time.Hour,
		// ResumeRestart with no checkpoint of its own: the dirty set IS the
		// resume state. A processed book's mark is gone, so a restarted run
		// pages the set from the start and finds only what is still owed
		// (the source is Unordered, so no cursor is kept).
		ResumePolicy:   opsregistry.ResumeRestart,
		ConcurrencyKey: identificationAdvanceOpID,
		DependsOn:      []string{"metadata.candidate-fetch", "metafetch.asin-backfill", catalogHarvestOpID},
		// What Item writes: the candidate cache row (through the existing
		// per-book fetch) and the ident: keys (the state index moves with the
		// cache row; the reason and the mark are the driver's own). It does
		// not write the book row, so it does not declare books.
		Writes: []opsregistry.Resource{
			opsregistry.Resource(bookres.MetadataCache),
			opsregistry.Resource(bookres.Indexes),
		},
		Permissions:  []auth.Permission{auth.PermSettingsManage},
		Capabilities: []opsregistry.Capability{opsregistry.CapLibraryRead, opsregistry.CapLibraryWrite, opsregistry.CapNetworkGeneric},
		Run:          s.runIdentificationAdvanceOp,
	}
}

func (s *Server) runIdentificationAdvanceOp(ctx context.Context, raw json.RawMessage, reporter opsregistry.Reporter) error {
	var p identificationAdvanceParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &p); err != nil {
			return fmt.Errorf("%s: decode params: %w", identificationAdvanceOpID, err)
		}
	}
	dryRun, err := opmode.ResolveDryRun(identificationAdvanceOpID, p.DryRun, p.DryRunCamel)
	if err != nil {
		return err
	}
	h := headIdentAdvance{s: s}
	return identificationAdvanceCore(ctx, identAdvanceEnv{
		t7Env:  t7HeadEnv(reporter, !dryRun),
		Pool:   func(int) t7ItemsFunc { return t7HeadItems(reporter) },
		Store:  h,
		Writer: h,
	})
}
