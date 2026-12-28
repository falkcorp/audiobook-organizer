// file: internal/server/entities_ops_head_test.go
// guid: 7fdb2222-7f5c-4ba3-a573-eafbbddf0e14

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"time"

	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

// RegisterAuthorMergeOp registers the "entities.author-merge" v2 OperationDef.
func (s *Server) RegisterAuthorMergeOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.authorMergeDef())
}

// RegisterResolveProductionAuthorOp registers the
// "entities.resolve-production-author" v2 OperationDef.
func (s *Server) RegisterResolveProductionAuthorOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.resolveProductionAuthorDef())
}

// authorMergeDef is HEAD's definition; its rationale is on authorMergeNative.
func (s *Server) authorMergeDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              authorMergeOpID,
		Liveness:        opsregistry.LivenessManual,
		Plugin:          "entities",
		DisplayName:     "Author Merge",
		Description:     "Merge one or more author records into a single canonical author, relinking all associated books.",
		DefaultPriority: opsregistry.PriorityNormal,
		Cancellable:     true,
		// Interactive: a person triggered this merge and is waiting on it, so it does
		// not wait out the post-restart startup warmup (see NoWarmupWait).
		NoWarmupWait: true,
		Timeout:      2 * time.Hour,
		// ResumeRequeue (was ResumeDrop, RESUME AUDIT 2026-09-11 (b); re-audited
		// 2026-12-07): a re-run from zero cannot double-merge. mergeAuthorsInto reads
		// the tombstone and skips, with no writes, an id already merged into keep; a
		// partly merged author lists only its remaining books, so no ledger row repeats.
		ResumePolicy:   opsregistry.ResumeRequeue,
		ConcurrencyKey: authorMergeOpID,
		Permissions:    []auth.Permission{auth.PermLibraryEditMetadata},
		Capabilities:   []opsregistry.Capability{opsregistry.CapLibraryRead, opsregistry.CapLibraryWrite},
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter opsregistry.Reporter) error {
			var p authorMergeOpParams
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &p); err != nil {
					return fmt.Errorf("author-merge: decode params: %w", err)
				}
			}
			h := headEntities{s: s}
			return authorMergeCore(ctx, p, authorMergeEnv{
				t7Env:     t7HeadEnv(reporter, true),
				Writer:    h,
				StandDown: s.t7HeadAuthorStandDown(taskkit.OpID(reporter)),
			})
		},
	}
}

// holdAuthorMergeStandDown stands the library scanner down for an author-merge
// apply and returns the release to defer. It is the series merge's gate
// (dedup.MergeSeriesOptions.Scan) for the author merge loop, and fails CLOSED the
// same way: without an op id the undo-ledger rows would be unattributable and the
// gate has no holder key, and a scan that will not park refuses the run, so the
// caller writes nothing in either case. The release is always safe to call.
//
// The ops' ConcurrencyKey stays "entities.author-merge", and library.scan's key is
// not touched: the stand-down is the registry's separate interlock against it.
func (s *Server) holdAuthorMergeStandDown(ctx context.Context, opID, reason string) (release func(), err error) {
	if opID == "" {
		return nil, fmt.Errorf(
			"refusing to apply without an operation id: its undo-ledger rows would be unattributable and the scan stand-down is keyed by it")
	}
	release, aerr := s.scanGate().AcquireScanStandDown(ctx, opID, reason)
	if aerr != nil {
		return nil, fmt.Errorf("refusing to apply while a library.scan is running or queued: %w", aerr)
	}
	if release == nil {
		release = func() {}
	}
	return release, nil
}

// resolveProductionAuthorDef is HEAD's definition; its rationale is on resolveProductionAuthorNative.
func (s *Server) resolveProductionAuthorDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              resolveProductionAuthorOpID,
		Liveness:        opsregistry.LivenessManual,
		Plugin:          "entities",
		DisplayName:     "Resolve Production Author",
		Description:     "Attempt to discover real authors for books attributed to a production company via metadata lookups and AI cover analysis.",
		DefaultPriority: opsregistry.PriorityNormal,
		Cancellable:     true,
		Timeout:         2 * time.Hour,
		// ResumeRequeue (was ResumeDrop, RESUME AUDIT 2026-09-11 (b)): the work list
		// is derived at run time (every book still attributed to the production
		// company), so a re-run after a restart skips the books an earlier attempt
		// resolved. The cost is one more metadata lookup and paid AI cover call per
		// book that failed, bounded to one extra attempt per restart.
		ResumePolicy:   opsregistry.ResumeRequeue,
		ConcurrencyKey: resolveProductionAuthorOpID,
		Permissions:    []auth.Permission{auth.PermLibraryEditMetadata},
		Capabilities:   []opsregistry.Capability{opsregistry.CapLibraryRead, opsregistry.CapLibraryWrite, opsregistry.CapNetworkGeneric},
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter opsregistry.Reporter) error {
			var p resolveProductionAuthorOpParams
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &p); err != nil {
					return fmt.Errorf("resolve-production-author: decode params: %w", err)
				}
			}
			h := headEntities{s: s}
			return resolveProductionAuthorCore(ctx, p, resolveProductionAuthorEnv{
				t7Env: t7HeadEnv(reporter, true), Store: h, Writer: h, AI: s.aiParserOrDisabled(),
				LockBook: holdBookSet(ctx, h.GetBookByID, s.applyBookLockSet),
			})
		},
	}
}

func (h headEntities) CreateAuthor(name string) (*database.Author, error) {
	return h.s.Ops().CreateAuthor(name)
}

func (h headEntities) GetBooksByAuthorIDWithRoleCore(authorID int) ([]database.BookCore, error) {
	return h.s.Ops().GetBooksByAuthorIDWithRoleCore(authorID)
}

func (h headEntities) GetAuthorByID(id int) (*database.Author, error) {
	return h.s.Ops().GetAuthorByID(id)
}

func (h headEntities) GetAuthorByName(name string) (*database.Author, error) {
	return h.s.Ops().GetAuthorByName(name)
}

func (h headEntities) GetBookByID(id string) (*database.Book, error) {
	return h.s.Ops().GetBookByID(id)
}
