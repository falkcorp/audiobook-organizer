// file: internal/server/entities_ops_head_test.go
// guid: 7fdb2222-7f5c-4ba3-a573-eafbbddf0e14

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

// RegisterAuthorMergeOp registers the "entities.author-merge" v2 OperationDef.
func (s *Server) RegisterAuthorMergeOp(reg *headops.Registry) error {
	return reg.RegisterOp(s.authorMergeDef())
}

// RegisterResolveProductionAuthorOp registers the
// "entities.resolve-production-author" v2 OperationDef.
func (s *Server) RegisterResolveProductionAuthorOp(reg *headops.Registry) error {
	return reg.RegisterOp(s.resolveProductionAuthorDef())
}

// authorMergeDef is HEAD's definition; its rationale is on authorMergeNative.
func (s *Server) authorMergeDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      authorMergeOpID,
		Timeout: 2 * time.Hour,
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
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
func (s *Server) resolveProductionAuthorDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      resolveProductionAuthorOpID,
		Timeout: 2 * time.Hour,
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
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
