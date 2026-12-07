// file: internal/plugins/maintenance/probe_directory_books_head_test.go
// version: 1.0.0
// guid: 344a15da-d7f0-4367-9931-42e7fe13da96
// last-edited: 2026-12-07

// Package maintenance — op maintenance.probe-directory-books.
//
// TIER 2 OF FIRST AID: re-decide, with measured evidence, the directory-shaped
// books that tier 1 could only park.
//
// 🔴 THE PROBLEM THIS EXISTS TO CLOSE. maintenance.relink-unlinked-books
// relinked 16.0k of 17,149 unlinked books. The 1,019 that went to review are NOT
// unknowable — they were never MEASURED. classifyUnlinked calls
// linkintegrity.ClassifyDir(names, subdirs, nil): durations are always nil,
// because a whole-library pass over 44,887 books can afford one DB read and one
// os.Stat per book and nothing more. ClassifyDir's series guard cannot fire
// without durations, so it refuses — correctly — and every multi-file folder
// lands in review carrying the reason "no durations are known — cannot rule out
// a series".
//
// That refusal is right at tier 1 and wrong as a final answer. Tier 2's whole
// premise is that the flagged set is small enough (~1,019 folders, not 44,887
// books) to afford what tier 1 could not: an ffprobe per audio file. This op
// spends exactly that, then re-runs THE SAME classifier with the durations
// filled in.
//
// SAME CLASSIFIER, NOT A SECOND ONE. Detection reuses classifyUnlinked from
// relink_unlinked.go and the verdict comes from linkintegrity.ClassifyDirProbed,
// which wraps ClassifyDir. Writing a parallel classifier here would let tier 1
// and tier 2 drift into disagreeing about the same folder, which is worse than
// either being wrong on its own.
//
// 🔴 ABSENT EVIDENCE MEANS "CANNOT VERIFY", NEVER "REFUTED". A probe that fails
// contributes NOTHING to the verdict — never a zero. A zero duration reads as
// "short file, therefore a chapter, therefore safe to merge", and that exact
// substitution disabled the regroup series guard across 97.5% of the review
// queue and nearly merged 41 of 43 distinct novels. The invariant is carried
// structurally by linkintegrity.ProbedDuration's OK flag rather than by
// convention, and a folder with ANY unprobeable file stays in review.
//
// The same rule governs a missing ffprobe: the op refuses to start rather than
// classifying all 1,019 folders as unknown-duration, which would look like a
// successful run that simply found nothing to do.
//
// 🔴 DATA-LOSS SAFETY. Like relink_unlinked.go, this file contains NO UpdateBook
// call — the defence is structural, not a promise. This repo's dominant incident
// class is the write-back wipe (a bare UpdateBook clearing AcoustIDFingerprint /
// Author / Series). The only write here is CreateBookFile, which is additive.
//
// DRY RUN BY DEFAULT, matching its tier-1 sibling: nothing is written unless the
// caller passes {"apply": true}.
package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

// probeDirParams configures the op.
type probeDirParams struct {
	// Apply gates every write. False (the default) makes this a pure re-classifier
	// that reports what the measured durations would change.
	Apply bool `json:"apply"`
	// Limit caps how many folders are LINKED this run (0 = no cap). Probing and
	// re-classification always cover the whole flagged set, mirroring
	// relink-unlinked-books: a capped run must never look like a clean bill of
	// health, so the cap applies to the writes and never to the measurement.
	Limit int `json:"limit"`
}

func (p *Plugin) probeDirectoryBooksDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              "maintenance.probe-directory-books",
		Preview:         sdk.PreviewSpec{Params: probeDirParams{}},
		Liveness:        sdk.LivenessRunItems,
		Plugin:          "maintenance",
		DisplayName:     "Probe directory-shaped books (tier 2 · re-classify)",
		Description:     probeDirectoryBooksHelp,
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityNormal,
		// Shares tier 1's key: both ops create book_file rows for the same
		// unlinked population, and running them concurrently would let each see
		// a half-repaired library.
		ConcurrencyKey: "maintenance.relink-unlinked-books",
		Cancellable:    true,
		Isolate:        false,
		Timeout:        120 * time.Minute,
		Capabilities:   []sdk.Capability{sdk.CapLibraryRead, sdk.CapFilesRead, sdk.CapLibraryWrite},
		Run:            p.runProbeDirectoryBooks,
	}
}

func (p *Plugin) runProbeDirectoryBooks(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
	params := probeDirParams{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return fmt.Errorf("invalid params: %w", err)
		}
	}
	env := probeDirectoryBooksEnv{t6g6Env: t6g6HeadEnv(reporter, params.Apply)}
	// The store is fetched by the core AFTER its ffprobe refusal, as HEAD did
	// ("before the store is even fetched"). A nil OpsStore leaves env.Store nil (a
	// typed-nil adapter would hide it), so the core's "database not initialized"
	// check still fires.
	env.Resolve = func() (probeDirectoryBooksStore, probeDirectoryBooksWriter) {
		store := p.t6g6HeadOpsStore()
		if store == nil {
			return nil, nil
		}
		return t6g6HeadStore{OpsStore: store}, t6g6HeadWriter{deps: p.deps, store: store}
	}
	return probeDirectoryBooksCore(ctx, params.Limit, env)
}
