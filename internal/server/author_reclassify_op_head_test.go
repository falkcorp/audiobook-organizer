// file: internal/server/author_reclassify_op_head_test.go
// guid: ef9f98cc-574c-4328-93c2-4f100157a9bc

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers/entities"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"time"

	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

// RegisterAuthorReclassifyOp registers the "entities.author-reclassify" v2 OperationDef.
func (s *Server) RegisterAuthorReclassifyOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.authorReclassifyDef())
}

// authorReclassifyDef is HEAD's definition; its rationale is on authorReclassifyNative.
func (s *Server) authorReclassifyDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              entities.AuthorReclassifyOpID,
		Liveness:        opsregistry.LivenessManual,
		Plugin:          "entities",
		DisplayName:     "Author Reclassify as Narrator",
		Description:     "Turn an author into a narrator of the same name: every book credited to the author gains a narrator credit and loses the author credit, and the author record is deleted. Undoable.",
		DefaultPriority: opsregistry.PriorityNormal,
		// Interactive: a person pressed the button and is waiting on it.
		NoWarmupWait: true,
		Timeout:      time.Hour,
		// ResumeRequeue (was ResumeDrop, RESUME AUDIT 2026-10-30): a re-run after a
		// restart finds the author gone (a clean 404-shaped failure, no writes) or
		// half moved; moved books no longer link to it, so only the rest are moved
		// and journaled, and the narrator is find-or-create.
		ResumePolicy: opsregistry.ResumeRequeue,
		// The SAME key as entities.author-merge and ai.author-scan-apply: all three
		// rewrite book_authors and delete authors, and the registry serializes runs
		// that share a key, so a reclassify cannot interleave with a merge on the
		// same rows.
		ConcurrencyKey: "entities.author-merge",
		Permissions:    []auth.Permission{auth.PermLibraryEditMetadata},
		Capabilities:   []opsregistry.Capability{opsregistry.CapLibraryRead, opsregistry.CapLibraryWrite},
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter opsregistry.Reporter) error {
			var p authorReclassifyOpParams
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &p); err != nil {
					return fmt.Errorf("author-reclassify: decode params: %w", err)
				}
			}
			progress := registryProgressAdapter{r: reporter}
			opID := taskkit.OpID(reporter)
			msg, err := s.runAuthorReclassify(ctx, opID, p.AuthorID)
			if err != nil {
				_ = progress.Log("error", err.Error(), nil)
				return err
			}
			_ = progress.Log("info", msg, nil)
			return nil
		},
	}
}

// runAuthorReclassify is HEAD's body: authorReclassifyCore over the server's ops
// store, the server's caches and the scan gate's stand-down.
func (s *Server) runAuthorReclassify(ctx context.Context, opID string, authorID int) (string, error) {
	store := s.storeForWiring()
	env := authorReclassifyEnv{
		Live: true, OpID: opID,
		Store:  store,
		Writer: headAuthorReclassifyWriter{authorReclassifyStoreWrites: store, s: s},
		StandDown: func(ctx context.Context, reason string) (t7Hold, error) {
			release, err := s.holdReclassifyStandDown(ctx, opID, reason)
			if err != nil {
				return t7Hold{}, err
			}
			return t7Hold{
				Renew:  func() bool { return s.scanGate().RenewScanStandDown(opID) },
				Finish: func(runErr error) error { release(); return runErr },
			}, nil
		},
	}
	return authorReclassifyCore(ctx, authorID, env)
}

// holdReclassifyStandDown stands the library scanner down for the reclassify and
// returns the release to defer: a concurrent library.scan rewrites book_authors on
// the rows the reclassify moves. It fails CLOSED, like the series ops: without an op
// id the undo rows would be unattributable and the gate has no holder key, and a
// scan that will not park refuses the run before any write. The release is always
// safe to call.
//
// This duplicates holdAuthorMergeStandDown from PR #4302 (author merge), which was
// not on main when this was written; swap this for that helper once both land.
func (s *Server) holdReclassifyStandDown(ctx context.Context, opID, reason string) (release func(), err error) {
	if opID == "" {
		return nil, fmt.Errorf(
			"refusing to reclassify without an operation id: its undo-ledger rows would be unattributable and the scan stand-down is keyed by it")
	}
	release, aerr := s.scanGate().AcquireScanStandDown(ctx, opID, reason)
	if aerr != nil {
		return nil, fmt.Errorf("refusing to reclassify while a library.scan is running or queued: %w", aerr)
	}
	if release == nil {
		release = func() {}
	}
	return release, nil
}
