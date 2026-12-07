// file: internal/plugins/maintenance/chapters_backfill_head_test.go
// version: 1.0.0
// guid: 1b3720ae-a514-4de2-a92b-5f86e4a14b82
// last-edited: 2026-12-07

// Package maintenance — op maintenance.chapters-backfill.
//
// 🔴 THE PROBLEM THIS EXISTS TO CLOSE. Chapter extraction is a WRITE-PATH-ONLY
// feature. database.SaveChaptersForBook has exactly one non-test caller —
// scanner.PersistChaptersForBook (internal/scanner/process_file.go:259) — and
// that is reached only from the saveBook success branch (scanner.go:851,
// scanner.go:1035). The feature landed 2026-07-30; the library predates it, and
// an incremental scan skips unchanged files via the scan cache. So no book that
// already existed has ever been probed, and none ever will be.
//
// The failure is SILENT because the read path has a fallback. When no chapters
// are persisted, handlers/abs/mapper.go:243 calls audioutil.SynthesizeChapters
// over the track list. For a multi-file book that is one chapter per file, which
// looks plausible. For a SINGLE-FILE book it is ONE CHAPTER SPANNING THE WHOLE
// CONTAINER — a 24-hour audiobook served as one unnavigable block, titled with
// the book's own name. A missing chapter list would have rendered blank and been
// reported; a plausible wrong one was not.
//
// Measured on production 2026-08-13, before this op existed:
//
//	500 ABS items sampled  → numChapters == numAudioFiles in 500/500
//	213 of them single-file containers over 10,000s → ALL reported exactly 1 chapter
//	40 random .m4b/.m4a on disk → 19 carry real embedded markers (16–118 each)
//	14 days of logs → 0 PersistChaptersForBook warnings (it is not failing; it never runs)
//
// SINGLE-FILE ONLY, DELIBERATELY. Multi-file books are out of scope and skipped.
// Their persisted form (one chapter per file, synthesized from BookFile
// durations) is byte-identical to what the mapper already computes at request
// time, so persisting it changes no API response — while introducing a staleness
// hazard the read path cannot detect: len(stored) > 0 short-circuits the live
// synthesis, so a persisted list would silently win over the correct one after a
// book gains or loses a file. There is no invalidation hook for that today. The
// bug is entirely in the single-file population, and that is what this op fixes.
//
// 🔴 "PROBED, FOUND NONE" IS NOT REPRESENTABLE, SO THIS OP RE-PROBES.
// SaveChaptersForBook deletes the key on an empty slice
// (pebble_store_chapters.go:63), so a book with no embedded markers is
// byte-identical to a book that was never examined. Every run therefore
// re-ffprobes that population — roughly half of single-file containers, on the
// 40-file sample. That is accepted rather than fixed here: the only durable
// marker available is internal/operations/freshness, which today has ZERO
// non-test callers and would need a new ServerDeps accessor plus server wiring
// to reach an op. That plumbing is a wider change than this op's benefit
// justifies while the op is MANUAL-TRIGGER ONLY. `-show_chapters` reads the
// container header, so a re-probe is cheap. If this op is ever given a Schedule,
// wire the freshness stamp FIRST — a nightly re-probe of every markerless
// container is a different cost profile than an occasional manual run.
//
// DATA-LOSS SAFETY. There is no UpdateBook call in this file, and that is
// structural rather than a promise: this repo's dominant incident class is the
// write-back wipe, where a bare whole-row UpdateBook clears AcoustIDFingerprint
// or Author. The only write here is SaveChaptersForBook, which touches one
// dedicated Pebble keyspace (chapters:<bookID>) and no book row. Reverting a
// book is DeleteChaptersForBook, which restores exactly the state production is
// in today.
//
// DRY RUN BY DEFAULT, matching probe_directory_books.go: nothing is written
// unless the caller passes {"apply": true}.
package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime"
	"time"

	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) chaptersBackfillDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:          t6g2ChaptersBackfillID,
		Preview:     sdk.PreviewSpec{Params: chaptersBackfillParams{}},
		Liveness:    sdk.LivenessRunItems,
		Plugin:      "maintenance",
		DisplayName: t6g2ChaptersBackfillTitle,
		Description: t6g2ChaptersBackfillHelp,
		// ResumeRestart, not Drop. This op has the longest Timeout in the
		// codebase (24h) and re-enumerates the whole library, so an interrupted
		// run used to throw away a day of ffprobe work. Every item is
		// self-contained — it probes and persists inside the item function and
		// accumulates nothing that a later phase consumes — and it is
		// explicitly idempotent, skipping any book that already has stored
		// chapters. Those two properties are what make a watermark safe here;
		// they are exactly what maintenance.duration-backfill lacks, which is
		// why that op stays on Drop.
		//
		// The overwrite parameter removes the skip, so re-reading this comment
		// literally it no longer holds for such a run. The watermark is still
		// safe there for a different reason: a re-probe of the same container
		// yields the same markers, so a book re-processed after a restart is
		// written the identical timeline it was written before. Idempotency is
		// the property that matters, and overwrite preserves it; the skip was
		// only ever the cheap way of achieving it. Overwrite is additionally
		// confined to an explicit book_ids cohort, which bounds any re-work to
		// the size of that list.
		ResumePolicy:    sdk.ResumeRestart,
		DefaultPriority: sdk.PriorityLow,
		// This key serialises chapters-backfill with itself only: no other op
		// declares it (probe-directory-books' own key is
		// maintenance.relink-unlinked-books), so it shares no lane with the
		// other whole-library probe op despite the name.
		ConcurrencyKey: "maintenance.probe-directory-books",
		Cancellable:    true,
		Isolate:        false,
		Timeout:        24 * time.Hour,
		// No Writes resources declared: this op writes only the chapters:
		// keyspace, never a Book or BookFile row, so the dispatcher's write-set
		// gate has nothing to serialize it against. Declaring ResBooks here
		// would misdescribe it and needlessly block it behind every book writer.
		Capabilities: []sdk.Capability{
			sdk.CapLibraryRead,
			sdk.CapLibraryWrite,
			sdk.CapFilesRead,
			sdk.CapFilesExecute,
			sdk.CapSubprocessSpawn,
		},
		Run: p.runChaptersBackfill,
	}
}

func (p *Plugin) runChaptersBackfill(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
	params := chaptersBackfillParams{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return fmt.Errorf("invalid params: %w", err)
		}
	}
	env := headT6G2Wire(headT6G2Env(p, reporter), p, p.deps.OpsStore())
	env.Checkpoint = reporter.Checkpoint
	env.Items = headT6G2Items(reporter, runtime.NumCPU())
	_, err := runChaptersBackfillCore(ctx, params, env)
	return err
}
