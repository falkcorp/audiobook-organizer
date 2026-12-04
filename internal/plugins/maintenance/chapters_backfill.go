// file: internal/plugins/maintenance/chapters_backfill.go
// version: 1.9.3
// guid: 5d3b7e14-9c62-4a8f-b0d7-2e6194af8c35
// last-edited: 2026-11-14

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
	"log/slog"
	"os"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/audioutil"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/chaptersource"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
	"github.com/falkcorp/mediacore/tasks"
)

// chaptersBackfillParams configures the op.
type chaptersBackfillParams struct {
	// Apply gates every write. False (the default) makes this a pure reporter
	// that measures what WOULD be persisted.
	Apply bool `json:"apply"`
	// Limit caps how many books are WRITTEN this run (0 = no cap). Probing
	// always covers the whole library, mirroring probe-directory-books: a
	// capped run must never look like a clean bill of health, so the cap
	// applies to the writes and never to the measurement.
	Limit int `json:"limit"`
	// BookIDs restricts the run to an explicit set. Used to exercise the op
	// against a bounded cohort before a whole-library pass. bookIds
	// (camelCase) is accepted as a request alias; sending both with
	// different, non-empty lists is an error rather than a silent pick.
	BookIDs      []string `json:"book_ids,omitempty"`
	BookIDsCamel []string `json:"bookIds,omitempty"`

	// Overwrite REPLACES chapters that are already persisted instead of
	// skipping the book. It exists because "has chapters" and "has CORRECT
	// chapters" are the same thing to every reader in this codebase: the skip
	// check below and mapper.go's loadChapters both test only len(stored) > 0,
	// so a book holding two junk rows is indistinguishable from a book holding
	// a real 94-chapter timeline. Found in production on
	// 01M0Z06VXNTSN1Q23YMVQQR823, whose container carries 94 markers while
	// Pebble held a zero-length chapter plus one spanning the whole book — a
	// timeline that renders as unnavigable in the player.
	//
	// 🔴 REFUSED unless BookIDs is non-empty AND Apply is set. A library-wide
	// overwrite is not a repair, it is an unreviewable rewrite of every stored
	// timeline including ones a re-probe would render WORSE (a container whose
	// markers were since stripped would go from a good stored timeline to
	// none). Repair is per-book and deliberate, so the parameter is too.
	Overwrite bool `json:"overwrite,omitempty"`

	// ResumeFrom is the contiguous-completion watermark a previous attempt
	// reached: every item below it is provably finished. RunItems slices the
	// work at this index. The registry merges checkpoint JSON back into params
	// on ResumeRestart (registry/resume.go), so this arrives populated on a
	// resumed run and is zero on a fresh one.
	//
	// The watermark is only meaningful against a STABLE item order, which is
	// why runChaptersBackfill sorts the IDs. Books created or deleted between
	// attempts still shift positions; because IDs are monotonic, creations land
	// past the watermark and are unaffected, while a deletion below it shifts
	// the tail left and leaves a few books unexamined until the next run. That
	// is bounded and self-correcting, and it is the reason resuming is an
	// optimisation here rather than a correctness mechanism.
	ResumeFrom int `json:"resumeFrom,omitempty"`

	// AlreadyPersisted carries the write count across a restart so Limit stays
	// a cap on the WHOLE operation rather than on each attempt. Without it a
	// twice-restarted run with limit=100 could write 300 books while every
	// individual attempt honoured its cap.
	AlreadyPersisted int `json:"alreadyPersisted,omitempty"`
}

// isDegenerateTimeline reports whether a STORED chapter list is self-evidently
// broken, independent of the container it came from.
//
// Two shapes qualify, and both were measured in production on 2026-09-22:
//
//   - any chapter with EndSec <= StartSec. A zero-length chapter cannot be
//     played or seeked to. 47 books carried one.
//   - every chapter starting at 0 when there is more than one. Chapters are a
//     partition of the running time; overlapping from zero means the list was
//     never a timeline. 42 books carried this, the owner's included.
//
// Both come from the same origin: the scanner persists one chapter per FILE for
// a multi-file book, so a book that briefly had a phantom second book_file row
// got a two-entry list — the phantom contributing a 0 -> 0 chapter — which then
// outlived the row. mapper.go short-circuits on len(stored) > 0, so it won.
//
// Deliberately NOT a general correctness check. It does not compare against the
// container's real markers or the book duration: a timeline that is merely
// STALE is indistinguishable from a correct one without re-probing, and this
// predicate gates a DELETE. It answers only "is this list broken on its face",
// so a false positive is impossible without the data already being unusable.
func isDegenerateTimeline(stored []database.Chapter) bool {
	if len(stored) == 0 {
		return false
	}
	allStartAtZero := len(stored) > 1
	for _, c := range stored {
		if c.EndSec <= c.StartSec {
			return true
		}
		if c.StartSec != 0 {
			allStartAtZero = false
		}
	}
	return allStartAtZero
}

// chaptersBackfillCheckpointEvery is how many completed books pass between
// checkpoint writes. It trades checkpoint volume against how much work a
// restart repeats: at 200 a killed run re-probes at most 200 containers, while
// a 63,000-book library writes ~315 checkpoints rather than 63,000.
const chaptersBackfillCheckpointEvery = 200

// chapterProbeTimeout bounds one ffprobe invocation. Mirrors
// probe_directory_books.go's probeFileTimeout: ffprobe reads only the container
// header, so this exists for a wedged mount, not a slow file.
const chaptersBackfillProbeTimeout = 20 * time.Second

// minPersistableChapters is the threshold below which a probe result is NOT
// written.
//
// One chapter is exactly what the mapper already synthesizes for a single-file
// book, so persisting it changes no response — it only converts "we never
// looked" into "we looked and found nothing", which the store cannot represent
// anyway (an empty save is a delete). Writing it would fabricate a row that is
// indistinguishable from a measured one. Two is the smallest count that makes a
// book navigable.
const minPersistableChapters = 2

// probeChaptersFn is the injection seam for tests, wired to the real
// implementation in production. Tests that swap it must not run in parallel and
// must restore via t.Cleanup — it is process-global. Mirrors the seam
// probe_directory_books.go establishes for ProbeDurationSeconds.
var probeChaptersFn = audioutil.ProbeChapters

// chapterPersister is the narrow slice of the store this op needs beyond the
// Store interface. Declared as an assertion target rather than requiring
// *database.PebbleStore so a future backend that implements the same two
// methods works unchanged — and so a backend that does NOT gets a clear refusal
// instead of a nil-pointer panic.
//
// 🔴 RESOLVE IT WITH database.AsCapability, NEVER A BARE ASSERTION. deps.OpsStore()
// returned Server.store, which was REPLACED by the *server.indexedStore decorator
// (removed in 07-S3) once the search index opened. That decorator embedded
// database.Store, so only methods on THAT interface are promoted — and the
// chapter methods are not on it. A bare `store.(chapterPersister)` therefore
// fails in production while passing every test that hands the op a raw
// *PebbleStore.
//
// That is not hypothetical here: this op shipped with the bare assertion and its
// first production run refused with "store is *server.indexedStore, which does
// not persist chapters". It is also the third recorded instance of this exact
// bug — see AsPebbleStore's doc comment for the two prod jobs that were silently
// degraded for weeks by the same decorator. Those degraded SILENTLY because they
// had non-Pebble fallbacks; this one refused loudly, which is the only reason it
// was caught in one run.
type chapterPersister interface {
	GetChaptersForBook(bookID string) ([]database.Chapter, error)
	SaveChaptersForBook(bookID string, chapters []database.Chapter) error
}

// t6g2ChaptersBackfillID is HEAD's def ID; the native kind is "books." + it.
const t6g2ChaptersBackfillID = "maintenance.chapters-backfill"

// t6g2KindChaptersBackfill is the native kind (F5-07, rule R3).
const t6g2KindChaptersBackfill tasks.Kind = "books." + t6g2ChaptersBackfillID

// DisplayName and Description of the def, shared by HEAD's def and the native
// kind so the two cannot drift.
const (
	t6g2ChaptersBackfillTitle = "Backfill embedded chapters (single-file books)"
	t6g2ChaptersBackfillHelp  = "Extracts the embedded chapter timeline from single-file audiobook containers that have none " +
		"persisted, so the ABS API stops falling back to a one-chapter-spans-the-whole-book synthesis. Chapter " +
		"extraction only ever ran on the scanner's new-book save path, so every book predating 2026-07-30 was " +
		"never probed. Multi-file books are skipped deliberately: their persisted form is identical to the " +
		"live synthesis and would go stale undetectably. Refuses to run when ffprobe is unavailable. " +
		"DRY RUN unless {\"apply\": true}. Books that already have chapters are skipped unless " +
		"{\"overwrite\": true} is set, which REPLACES the stored timeline and requires an explicit " +
		"book_ids cohort — a stored timeline can be wrong, and every reader here tests only that it exists."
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

// chaptersBackfillCounters is the run tally. Every field is touched from
// multiple RunItems workers, so all of them are atomic rather than
// mutex-guarded — there is no invariant spanning two counters that would need
// them to move together.
// chaptersBackfillResolves reports whether path names an existing REGULAR
// file. Directories are rejected deliberately rather than incidentally: a
// multi-file book's Book.FilePath is its FOLDER, and handing a directory to
// ffprobe yields a confusing decode error instead of a clean skip. On the
// 2026-08-13 sample every recoverable Book.FilePath was a regular file (86
// regular, 0 directories), so this guard fires on nothing today — it is here so
// that stays true.
func chaptersBackfillResolves(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular()
}

type chaptersBackfillCounters struct {
	examined      atomic.Int64
	skipMultiFile atomic.Int64
	skipHasStored atomic.Int64
	// skipProtected counts books Overwrite left alone because their stored set
	// is detected or provider-sourced.
	skipProtected atomic.Int64
	// replaced counts books whose EXISTING chapters were overwritten. Kept
	// apart from persisted so a repair run's summary distinguishes a fill from
	// a rewrite — the two have very different blast radii.
	replaced atomic.Int64
	// cleared counts DEGENERATE stored timelines deleted because the container
	// had nothing to restore. Reported apart from persisted: one writes a real
	// timeline, the other removes a broken one so live synthesis can take over.
	cleared        atomic.Int64
	wouldClear     atomic.Int64
	skipNoPath     atomic.Int64
	probeFailed    atomic.Int64
	noChapters     atomic.Int64
	wouldPersist   atomic.Int64
	persisted      atomic.Int64
	persistFailed  atomic.Int64
	chaptersWorked atomic.Int64
	// recoveredViaBook counts books probed via Book.FilePath because the
	// BookFile row's path was populated but did not exist on disk. Reported on
	// its own line so a run's output distinguishes rows written from the
	// authoritative path from rows written from the fallback.
	recoveredViaBook atomic.Int64
}

func (c *chaptersBackfillCounters) summary(apply bool) string {
	verb := "would persist"
	n := c.wouldPersist.Load()
	clearVerb := "would clear"
	cleared := c.wouldClear.Load()
	if apply {
		verb = "persisted"
		n = c.persisted.Load()
		clearVerb = "cleared"
		cleared = c.cleared.Load()
	}
	return fmt.Sprintf(
		"examined=%d %s=%d (%d chapters, %d replacing existing) | %s=%d degenerate | skipped: multi-file=%d already-had=%d protected=%d no-path=%d | "+
			"no-markers=%d probe-failed=%d persist-failed=%d | recovered-via-book-path=%d",
		c.examined.Load(), verb, n, c.chaptersWorked.Load(), c.replaced.Load(), clearVerb, cleared,
		c.skipMultiFile.Load(), c.skipHasStored.Load(), c.skipProtected.Load(), c.skipNoPath.Load(),
		c.noChapters.Load(), c.probeFailed.Load(), c.persistFailed.Load(),
		c.recoveredViaBook.Load(),
	)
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

// runChaptersBackfillCore is the body shared by HEAD's shell and the native
// kind. params.Apply is the resolved write direction; reads come from
// env.Store, chapter writes go through env.Writer.
func runChaptersBackfillCore(ctx context.Context, params chaptersBackfillParams, env t6g2Env) (t6g2NoResult, error) {
	var err error
	store := env.Store
	if len(params.BookIDs) > 0 && len(params.BookIDsCamel) > 0 {
		// Order-insensitive: a resumed run's checkpoint always writes the
		// canonical book_ids key SORTED (see the sort.Strings(ids) below,
		// which mutates params.BookIDs in place since `ids` is the same
		// backing array), while requeueInPlace's checkpoint merge
		// (mergeJSONParams, internal/operations/registry/resume.go) keeps
		// the original request's unsorted bookIds key alongside it. A
		// resumed run that was originally submitted with the legacy bookIds
		// alias would otherwise see the same book set in two different
		// orders and be refused as "disagreeing" on every restart.
		a := slices.Clone(params.BookIDs)
		b := slices.Clone(params.BookIDsCamel)
		sort.Strings(a)
		sort.Strings(b)
		if !slices.Equal(a, b) {
			return t6g2NoResult{}, fmt.Errorf("book_ids and bookIds disagree; send one")
		}
	}
	if len(params.BookIDs) == 0 && len(params.BookIDsCamel) > 0 {
		params.BookIDs = params.BookIDsCamel
	}

	// ── refuse a library-wide overwrite ──────────────────────────────────────
	//
	// Overwrite is a repair tool, and a repair is something you can name the
	// subjects of. Without this guard a single `{"apply":true,"overwrite":true}`
	// re-probes and rewrites every stored timeline in the library, and any book
	// whose container lost its markers since the original extraction would be
	// left WORSE than before — the op would find fewer than
	// minPersistableChapters, skip the write, and leave the old rows in place
	// for some books while replacing others, with no record of which. Requiring
	// an explicit cohort keeps the blast radius equal to the list the caller
	// typed. Checked before ffprobe so a malformed request fails on its own
	// terms rather than on a missing binary.
	if params.Overwrite && len(params.BookIDs) == 0 {
		return t6g2NoResult{}, fmt.Errorf("refusing overwrite without book_ids: overwrite REPLACES stored chapter " +
			"timelines and is a per-book repair, not a library-wide pass — pass an explicit book_ids list")
	}
	if params.Overwrite && !params.Apply {
		env.Log(slog.LevelInfo, "overwrite requested on a DRY RUN — reporting what would be replaced, writing nothing")
	}

	// ── refuse to run without ffprobe ────────────────────────────────────────
	//
	// First, before anything else. Every probe would fail and the op would
	// report the same "no markers found" summary it reports against a library
	// that genuinely has none. Those two states must not look alike.
	ffprobePath, err := lookupFFprobeFn()
	if err != nil {
		return t6g2NoResult{}, fmt.Errorf("cannot run: this op extracts real chapter markers and has no fallback — %w", err)
	}
	env.Log(slog.LevelInfo, fmt.Sprintf("using ffprobe at %s", ffprobePath))

	if store == nil {
		return t6g2NoResult{}, fmt.Errorf("database not initialized")
	}
	if !store.Supports(t6g2CapChapters) {
		return t6g2NoResult{}, fmt.Errorf("cannot run: store is %s, which does not persist chapters "+
			"(and no store in its decorator chain does)", store.Describe())
	}
	if !params.Apply {
		env.Log(slog.LevelInfo, "DRY RUN — no chapters will be written")
	}

	ids := params.BookIDs
	if len(ids) == 0 {
		env.Progress(0, 0, "Enumerating library…")
		ids, err = store.ListBookIDs()
		if err != nil {
			return t6g2NoResult{}, fmt.Errorf("ListBookIDs: %w", err)
		}
	} else {
		env.Log(slog.LevelInfo, fmt.Sprintf("restricted to %d explicit book IDs", len(ids)))
	}

	// A resume watermark counts positions, so the positions have to mean the
	// same thing on the next attempt. Both stores happen to enumerate in ID
	// order today (Pebble iterates the book: keyspace, memdb the ID index), but
	// resuming correctly must not depend on two implementations continuing to
	// agree — that class of silent divergence is what #2399 was. Sorting here
	// makes the ordering contract local to this file and testable without a
	// database. It also covers the explicit-BookIDs path, where the caller's
	// order is arbitrary; this op is order-independent, so reordering is free.
	sort.Strings(ids)

	// Clamp rather than trust. A checkpoint written before books were deleted
	// can name a watermark past the current end; RunItems would return an empty
	// slice and the op would report success having examined nothing.
	resumeFrom := min(max(params.ResumeFrom, 0), len(ids))
	if resumeFrom > 0 {
		env.Log(slog.LevelInfo, fmt.Sprintf(
			"resuming at book %d/%d (%d already persisted by earlier attempts)",
			resumeFrom, len(ids), params.AlreadyPersisted))
	}

	// Writes completed by earlier attempts. Kept separate from c.persisted so
	// the end-of-run summary still reports what THIS attempt did, while Limit
	// is enforced against the operation's lifetime total.
	priorPersisted := int64(params.AlreadyPersisted)

	var c chaptersBackfillCounters

	// CONCURRENCY (CLAUDE.md mandate): a whole-library loop doing one subprocess
	// call per item is exactly the shape that hung dedup.full-scan for 3+ hours
	// on a single core. Every worker touches a disjoint book, and the only
	// shared state is the atomic counter block, so the pool needs no lock.
	runErr := env.Items(ctx, len(ids), t6g2Loop{
		Collect:       true,
		ProgressTotal: len(ids),
		ResumeFrom:    resumeFrom,
		// Throttle: one checkpoint per 200 completed books. The watermark is a
		// contiguous prefix, so a restart re-probes at most 200 books — cheap,
		// since a re-probe is a container-header read and books that already
		// have chapters short-circuit on a single Pebble get.
		CheckpointEvery: chaptersBackfillCheckpointEvery,
		// Every field is carried, not just the watermark. A checkpoint replaces
		// or is merged into the resumed run's params, so anything omitted here
		// comes back as its zero value: dropping Apply would silently downgrade
		// a live run to a dry run on restart, and dropping BookIDs would widen a
		// cohort run to the whole library. Dropping Overwrite would turn the
		// unfinished half of a repair run back into a skip-if-present pass,
		// leaving the books past the watermark holding the bad timeline the run
		// was started to replace — and reporting success.
		CheckpointState: func(_ context.Context, watermark int) error {
			return env.Checkpoint(chaptersBackfillParams{
				Apply:            params.Apply,
				Limit:            params.Limit,
				BookIDs:          params.BookIDs,
				Overwrite:        params.Overwrite,
				ResumeFrom:       watermark,
				AlreadyPersisted: int(priorPersisted + c.persisted.Load()),
			})
		},
		// Reports ELIGIBLE (= persisted + wouldPersist), not persisted. A dry
		// run never increments persisted, so a label reading it sat at zero for
		// the whole run and was indistinguishable from a run finding nothing —
		// the opposite of the truth on the first cohort pass, which found 33.
		Label: func(i, total int) string {
			return fmt.Sprintf("Books %d/%d (eligible=%d chapters=%d)",
				i+1, total, c.persisted.Load()+c.wouldPersist.Load(), c.chaptersWorked.Load())
		},
	}, func(ctx context.Context, bi int) error {
		id := ids[bi]
		c.examined.Add(1)

		// Already extracted — idempotent, the same rule the scanner applies.
		// Checked BEFORE the file read so a re-run over a mostly-done library
		// costs one Pebble get per book and nothing more.
		//
		// Under Overwrite the book is processed anyway and counted as a
		// replacement, which is the whole point of that parameter: a stored
		// timeline can be WRONG, and every other reader in this codebase tests
		// only that it is non-empty.
		replacing := false
		storedIsDegenerate := false
		if stored, err := store.GetChaptersForBook(id); err == nil && len(stored) > 0 {
			if !params.Overwrite {
				c.skipHasStored.Add(1)
				return nil
			}
			// Overwrite repairs a WRONG embedded or legacy timeline. A set the
			// detector or a provider wrote is better than the container's own
			// markers by construction (it ranks above them on the ladder,
			// chaptersource), so replacing it with embedded markers is a
			// downgrade, not a repair. Checked before the file is read.
			if src := database.ChapterSetSource(stored); src == chaptersource.Detected || chaptersource.IsProvider(src) {
				c.skipProtected.Add(1)
				return nil
			}
			replacing = true
			storedIsDegenerate = isDegenerateTimeline(stored)
		}

		files, ferr := store.GetBookFiles(id)
		if ferr != nil {
			c.skipNoPath.Add(1)
			return nil // a book that vanished mid-run is not this op's problem
		}
		if len(files) > 1 {
			c.skipMultiFile.Add(1)
			return nil
		}

		// Resolve the file to probe. The BookFile row is the more specific
		// source and wins when it RESOLVES — but "non-empty" is not "resolves".
		// A move/organize updates Book.FilePath and leaves the BookFile row
		// pointing at the old location, so a populated-but-stale path sails
		// past an emptiness check and dies 300ms later inside ffprobe, where it
		// is counted as a probe failure rather than the resolution failure it
		// is. Measured on the whole library 2026-08-13: probe-failed=16130,
		// 33.7% of single-file books. An independent `test -e` sweep over a
		// 400-book random sample agreed (88/295 = 29.8% missing, ruling out
		// ffprobe concurrency exhaustion), and of those 88, 86 had a
		// Book.FilePath that WAS a regular file on disk. Falling back on
		// non-existence rather than only on emptiness recovers them.
		path := ""
		if len(files) == 1 {
			path = strings.TrimSpace(files[0].FilePath)
		}
		if path == "" || !chaptersBackfillResolves(path) {
			if b, berr := store.GetBookByID(id); berr == nil && b != nil {
				if alt := strings.TrimSpace(b.FilePath); alt != "" && chaptersBackfillResolves(alt) {
					if path != "" {
						// Counted separately and NEVER folded into persisted:
						// these rows were written from a secondary path source,
						// and if that source turns out wrong there has to be a
						// way to find them again after the fact.
						c.recoveredViaBook.Add(1)
					}
					path = alt
				}
			}
		}
		if path == "" {
			c.skipNoPath.Add(1)
			return nil
		}

		probeCtx, cancel := context.WithTimeout(ctx, chaptersBackfillProbeTimeout)
		defer cancel()
		chs, perr := probeChaptersFn(probeCtx, ffprobePath, path)
		if perr != nil {
			// Swallowed per file, never fatal to the run — but COUNTED, so a
			// run where every probe failed cannot be mistaken for a library
			// with no markers.
			c.probeFailed.Add(1)
			env.Log(slog.LevelWarn, fmt.Sprintf("ProbeChapters(%s): %v", path, perr))
			return nil
		}
		if len(chs) < minPersistableChapters {
			c.noChapters.Add(1)

			// The container has nothing to restore. Without the clause below
			// the op returns here and a DEGENERATE stored timeline survives a
			// repair run that reported success — which is what happened on the
			// first production cohort: 21 of 31 books were repaired and 10 kept
			// their junk, because `overwrite` could replace a wrong timeline
			// but never clear an unrecoverable one.
			//
			// Clearing is the correct end state for those. SaveChaptersForBook
			// deletes the key on an empty slice, and mapper.go's loadChapters
			// then falls back to live synthesis — one chapter spanning the
			// container for a single-file book. That is strictly better than a
			// stored zero-length chapter, which renders as an unnavigable stub.
			//
			// 🔴 GATED ON storedIsDegenerate, NOT merely on Overwrite. A book
			// whose container LOST its markers since extraction still has a
			// good stored timeline, and deleting that would destroy the only
			// surviving copy — the "render WORSE" case this op's own Overwrite
			// doc warns about. We clear junk; we never clear data we cannot
			// reconstruct.
			if params.Overwrite && storedIsDegenerate {
				if !params.Apply {
					c.wouldClear.Add(1)
					return nil
				}
				if derr := env.Writer.SaveChaptersForBook(id, nil); derr != nil {
					c.persistFailed.Add(1)
					env.Log(slog.LevelWarn, fmt.Sprintf("clear chapters(%s): %v", id, derr))
					return nil
				}
				c.cleared.Add(1)
			}
			return nil
		}

		c.chaptersWorked.Add(int64(len(chs)))
		// replaced tracks the counter the summary reports, so it follows the
		// same verb: in a dry run it counts what WOULD be replaced, and on a
		// live run only what actually was. Counting it back at the stored-check
		// would inflate it with books whose probe later failed.
		if !params.Apply {
			c.wouldPersist.Add(1)
			if replacing {
				c.replaced.Add(1)
			}
			return nil
		}
		if params.Limit > 0 && priorPersisted+c.persisted.Load() >= int64(params.Limit) {
			c.wouldPersist.Add(1)
			return nil
		}

		dbChapters := make([]database.Chapter, len(chs))
		for i, ch := range chs {
			dbChapters[i] = database.Chapter{
				ID: ch.ID, StartSec: ch.StartSec, EndSec: ch.EndSec, Title: ch.Title,
				Source: chaptersource.Embedded,
			}
		}
		if serr := env.Writer.SaveChaptersForBook(id, dbChapters); serr != nil {
			c.persistFailed.Add(1)
			env.Log(slog.LevelWarn, fmt.Sprintf("SaveChaptersForBook(%s): %v", id, serr))
			return nil
		}
		c.persisted.Add(1)
		if replacing {
			c.replaced.Add(1)
		}
		return nil
	})

	summary := c.summary(params.Apply)
	if params.Limit > 0 && c.wouldPersist.Load() > 0 && params.Apply {
		summary += fmt.Sprintf(" | ⚠️ write cap %d reached — %d eligible books left unwritten",
			params.Limit, c.wouldPersist.Load())
	}
	env.Log(slog.LevelInfo, summary)
	env.Progress(len(ids), len(ids), summary)
	return t6g2NoResult{}, runErr
}

// t6g2ChaptersBackfillParallelism is HEAD's pool: one worker per CPU (one
// ffprobe subprocess per book).
func t6g2ChaptersBackfillParallelism() tasks.Parallelism { return tasks.CPU() }

func t6g2ChaptersBackfillMeta() t6g2Meta {
	return t6g2Meta{
		Kind:  t6g2KindChaptersBackfill,
		Title: t6g2ChaptersBackfillTitle,
		Help:  t6g2ChaptersBackfillHelp,
		// HEAD declares no Writes (it writes only the chapters: keyspace). The
		// Effects vocabulary (pkg/ops/effects.go) has no chapters constant, so
		// the per-book chapter rows are declared as books rather than coining a
		// name; see the PR's Review decisions.
		Effects:  tasks.Writes(t6g2Res(ops.ResBooks)...),
		Resume:   tasks.ResumeContinue,
		Priority: tasks.PriorityLow,
		Timeout:  24 * time.Hour,
		// Held by this kind alone: no other kind declares it (probe-directory-books
		// runs under the relink-unlinked-books key), so it is not a shared ffprobe
		// lane. The key is HEAD's, mapped 1:1.
		Key: "maintenance.probe-directory-books",
	}
}

func t6g2ChaptersBackfillKind(deps t6g2Deps, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	m := t6g2ChaptersBackfillMeta()
	par := t6g2ChaptersBackfillParallelism()
	run := func(rc *tasks.RC, raw json.RawMessage) (t6g2NoResult, error) {
		if err := t6g2RefuseModeKeys(m.Kind, raw); err != nil {
			return t6g2NoResult{}, err
		}
		params := chaptersBackfillParams{}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &params); err != nil {
				return t6g2NoResult{}, fmt.Errorf("invalid params: %w", err)
			}
		}
		// A checkpoint carries the watermark and the writes already done; the
		// rest of its params are the start params, which a restart reads again.
		var saved chaptersBackfillParams
		ok, err := rc.Restore(&saved)
		if err != nil {
			return t6g2NoResult{}, fmt.Errorf("%s: restore checkpoint: %w", m.Kind, err)
		}
		if ok {
			params.ResumeFrom, params.AlreadyPersisted = saved.ResumeFrom, saved.AlreadyPersisted
		}
		params.Apply = t6g2Live(rc)
		env, err := t6g2NativeEnv(rc, deps, par)
		if err != nil {
			return t6g2NoResult{}, err
		}
		return runChaptersBackfillCore(rc.Context(), params, env)
	}
	return tasks.Task(m.Kind, tasks.TaskSpec[json.RawMessage, t6g2NoResult]{Common: m.common(sched), Run: run})
}
