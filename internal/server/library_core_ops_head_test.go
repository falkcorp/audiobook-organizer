// file: internal/server/library_core_ops_head_test.go
// guid: 97822896-0098-4108-a769-bb93f2846f4f

package server

import (
	"context"
	"encoding/json"
	"fmt"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"time"
)

// RegisterLibraryScanOp registers the "library.scan" v2 OperationDef.
func (s *Server) RegisterLibraryScanOp(reg *headops.Registry) error {
	return reg.RegisterOp(s.libraryScanDef())
}

// RegisterLibraryImportOp registers the "library.import" v2 OperationDef — a
// manual, targeted import of one folder or file. Unlike library.scan it:
//   - never queues behind a full library scan (its ConcurrencyKey is
//     scan-process's, see below, not library.scan's);
//   - scans ONLY the given path (no full-library removal pass);
//   - validates the user-supplied path against configured import paths.
//
// It reuses the scanner's PerformScan (WalkDir handles both a directory and a
// single file), so a manual import goes through the exact same assembly + dedup +
// create pipeline as a scan — including (once wired) the import circuit breaker.
func (s *Server) RegisterLibraryImportOp(reg *headops.Registry) error {
	return reg.RegisterOp(s.libraryImportDef())
}

// RegisterLibraryOrganizeOp registers the "library.organize" v2 OperationDef.
func (s *Server) RegisterLibraryOrganizeOp(reg *headops.Registry) error {
	return reg.RegisterOp(s.libraryOrganizeDef())
}

// RegisterLibraryTranscodeOp registers the "library.transcode" v2 OperationDef.
func (s *Server) RegisterLibraryTranscodeOp(reg *headops.Registry) error {
	return reg.RegisterOp(s.libraryTranscodeDef())
}

// libraryScanDef is HEAD's definition; its rationale is on libraryScanCommon.
func (s *Server) libraryScanDef() headops.OperationDef {
	return headops.OperationDef{
		ID: libraryScanOpID,
		// 24h, raised from 4h on 2026-08-16. The 4h ceiling was not a safety
		// margin, it was a guillotine: measured against the production library
		// (63,044 books) a full scan runs at ~208 books/min, so it needed ~5h and
		// was killed at 4h having reached 41%. Every full scan was structurally
		// guaranteed to die before finishing, and the timeout kill looks identical
		// to a hang. A stuck scan is caught by the liveness check-in below, which
		// is the mechanism actually suited to detecting "stopped making progress";
		// a wall-clock ceiling only has to be loose enough not to fire on healthy
		// work.
		Timeout: 24 * time.Hour,
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
			var p scanner.LibraryScanParams
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &p); err != nil {
					return fmt.Errorf("library.scan: decode params: %w", err)
				}
			}
			_, err := libraryScanCore(ctx, p, libraryScanEnv{
				t7Env:  t7HeadCheckpointing(t7HeadEnv(reporter, true), reporter),
				Writer: headLibraryScan{s: s},
			})
			return err
		},
	}
}

// libraryImportDef is HEAD's definition; its rationale is on libraryImportNative.
func (s *Server) libraryImportDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      libraryImportOpID,
		Timeout: 4 * time.Hour,
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
			var p libraryImportParams
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &p); err != nil {
					return fmt.Errorf("parse import params: %w", err)
				}
			}
			h := headLibraryScan{s: s}
			return libraryImportCore(ctx, p, libraryImportEnv{
				t7Env:  t7HeadEnv(reporter, true),
				Store:  headLibraryImport{s: s},
				Writer: h,
			})
		},
	}
}

// libraryOrganizeDef is HEAD's definition; its rationale is on libraryOrganizeNative.
func (s *Server) libraryOrganizeDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      libraryOrganizeOpID,
		Timeout: 4 * time.Hour,
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
			var p libraryOrganizeParams
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &p); err != nil {
					return fmt.Errorf("library.organize: decode params: %w", err)
				}
			}
			_, err := libraryOrganizeCore(ctx, p, libraryOrganizeEnv{
				t7Env:  t7HeadEnv(reporter, true),
				Writer: headLibraryOrganize{s: s},
			})
			return err
		},
	}
}

// libraryTranscodeDef is HEAD's definition; its rationale is on libraryTranscodeNative.
func (s *Server) libraryTranscodeDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      libraryTranscodeOpID,
		Timeout: 6 * time.Hour,
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
			var p libraryTranscodeParams
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &p); err != nil {
					return fmt.Errorf("transcode: decode params: %w", err)
				}
			}
			h := headLibraryTranscode{s: s}
			return libraryTranscodeCore(ctx, p, libraryTranscodeEnv{
				t7Env:    t7HeadEnv(reporter, true),
				Store:    h,
				Writer:   h,
				LockBook: s.lockApplyBookWith,
			})
		},
	}
}

func (h headLibraryTranscode) GetBookByID(id string) (*database.Book, error) {
	return h.s.Ops().GetBookByID(id)
}
