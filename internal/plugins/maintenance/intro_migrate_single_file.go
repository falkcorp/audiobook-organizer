// file: internal/plugins/maintenance/intro_migrate_single_file.go
// version: 1.7.0
// guid: 6b0d94e7-1c58-4a32-bf07-9e5d2a17c630
// last-edited: 2026-11-17

package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"strings"
	"sync"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskmanage"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/transcribe"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
	"github.com/falkcorp/mediacore/tasks"
)

// introMigrateSingleFileKind is rule R3: the native kind of maintenance.intro-migrate-single-file.
const introMigrateSingleFileKind tasks.Kind = "books.maintenance.intro-migrate-single-file"

// Tier 0 of the per-file intro backfill: migrate the book-level transcript onto
// the file it came from, for books where "the file it came from" is knowable.
//
// Measured on the full library 2026-08-07 (all 44,875 books):
//
//	0 book_file rows   1,122   2.5%          0 files  <- unlinked, cannot migrate
//	1 file            33,780  75.3%     33,780 files  <- THIS TIER, zero GPU
//	2-5 files          2,884   6.4%      7,829 files
//	6-20 files         2,775   6.2%     34,601 files
//	21+ files          4,314   9.6%    228,681 files
//	                  ------                 -------
//	                  44,875                 304,891
//
// Three quarters of the library migrates here for free. The remaining tiers pay
// GPU; this one pays a Pebble write.
//
// 🔴 WHY SINGLE-FILE ONLY — this is a correctness constraint, not a scope cut.
//
// The book-level transcript does not record WHICH file produced it. The
// transcribe op retries a silent book against the SECOND audio file
// (intro_transcribe.go retry2), so for a multi-file book the stored transcript
// may have come from file 2 — and nothing distinguishes that from file 1.
// Copying it onto file 1 would assert a provenance the data cannot support.
//
// For a single-file book the ambiguity cannot arise: nthAudioFile returns ""
// once n >= len(audio) (intro_transcribe.go:64) and retry2 skips on an empty
// source (:644), so retry2 provably never fired. The transcript came from the
// one file, possibly via retry1's longer clip — same file either way.
//
// Books with ZERO book_file rows are skipped, not "migrated with no effect".
// Measured 2026-08-07 (todo.d dry-run arithmetic: 1,415 no-transcript − 147
// single-file − 145 multi-file ≈ 1,123): those ~1,122 books have NEITHER file
// rows NOR a book-level transcript. Relinking alone will not hand them a
// transcript — they need real GPU transcription after the relink. An earlier
// revision of this comment claimed they were "unlinked, not un-transcribed";
// the dry-run disproved that. migrateOneBook checks row shape BEFORE the
// transcript so they are reported as skip_no_book_file_rows, the more
// actionable of the two reasons.

// introMigrateParams controls the tier-0 migration.
type introMigrateParams struct {
	// DryRun reports what WOULD be written without writing it. Defaults to
	// TRUE: this op touches ~33,780 rows, and the counts per skip-reason are
	// the thing worth reading before any of that happens.
	// dryRun (camelCase) is accepted as an alias; sending both with different
	// values is refused by opmode.ResolveDryRun, never guessed at.
	DryRun      *bool `json:"dry_run,omitempty"`
	DryRunCamel *bool `json:"dryRun,omitempty"`
	// LastBookID resumes past a prior run's checkpoint.
	LastBookID string `json:"last_book_id,omitempty"`
	// Overwrite re-copies onto files that already carry a transcript. Off by
	// default so re-runs are cheap and idempotent.
	Overwrite *bool `json:"overwrite,omitempty"`
	// batch, set only by the per-batch child (F5-18h), confines the run to one
	// batch's books and the book_file rows its Subjects hold. Never decoded:
	// HEAD's shell and the whole-library parent leave it nil.
	batch *batchScope
}

// migrate outcome reasons — every book lands in exactly one, and the totals are
// reported. A book that is skipped must say WHY; "processed 44,875, wrote 33,780"
// with no account of the other 11,095 is the shape of report that hides a bug.
const (
	migrateWrote          = "wrote"
	migrateDryRun         = "would_write"
	migrateNoRows         = "skip_no_book_file_rows"
	migrateMultiFile      = "skip_multi_file_provenance"
	migrateNoTranscript   = "skip_book_has_no_transcript"
	migrateAlreadyPresent = "skip_file_already_has_transcript"
	migrateNoAudio        = "skip_no_audio_file"
	migrateWriteFailed    = "write_failed"
	// migrateOutOfScope is a batch child's refusal to write a file its Subjects do
	// not hold (the book's file set changed after the parent planned the batch).
	// Never produced outside a batch.
	migrateOutOfScope = "skip_file_outside_batch"
)

const introMigratePageSize = 500

func (p *Plugin) introMigrateSingleFileDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              "maintenance.intro-migrate-single-file",
		Preview:         sdk.PreviewSpec{Params: introMigrateParams{}},
		Liveness:        sdk.LivenessRunItems,
		Plugin:          "maintenance",
		DisplayName:     "Migrate intro transcripts to single-file books",
		Description:     "Tier 0 of the per-file intro backfill. Copies the book-level intro transcript onto the book's one BookFile row, for the ~33,780 single-file books (75.3% of the library). Zero GPU: it is a copy, not a transcription. Multi-file books are deliberately refused because the book-level transcript does not record which file produced it and the silence-retry path may have used file 2. Defaults to dry_run=true; pass dry_run=false to write.",
		ResumePolicy:    sdk.ResumeRestart,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.intro-migrate-single-file",
		// UpdateBookFile whole-row write-back on BookFile rows (reads Books).
		Writes:      []sdk.Resource{sdk.ResBookFiles},
		Reads:       []sdk.Resource{sdk.ResBooks},
		Cancellable: true,
		Isolate:     false,
		Timeout:     2 * time.Hour,
		// Pure DB work, no Whisper: pages complete in seconds, so the default
		// 5-minute no-progress watchdog is generous already. Left explicit so a
		// future change that adds I/O here has to think about it.
		ProgressTimeout: 5 * time.Minute,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runIntroMigrateSingleFile,
	}
}

// introMigrateResult is the run's per-reason tallies (HEAD logs them; the native
// run returns them).
type introMigrateResult struct {
	DryRun     bool           `json:"dry_run"`
	TotalBooks int            `json:"total_books"`
	Counts     map[string]int `json:"counts"`
}

// introMigrateEnv is what the core needs from its engine (rules R2 and R10).
type introMigrateEnv struct {
	t6g4Base
}

// introMigrateNativeParams is introMigrateParams for the native run: the mode
// comes from the start request, so dry_run, dryRun and apply are accepted only
// to be refused, and last_book_id and overwrite carry over.
type introMigrateNativeParams struct {
	LastBookID string `json:"last_book_id,omitempty"`
	Overwrite  *bool  `json:"overwrite,omitempty"`
	t6g4ModeKeys
}

// runIntroMigrateSingleFile is the v2 shell around runIntroMigrateSingleFileCore (rule R2 item 2).
func (p *Plugin) runIntroMigrateSingleFile(ctx context.Context, rawParams json.RawMessage, reporter sdk.Reporter) error {
	store := p.deps.OpsStore()
	if store == nil {
		return fmt.Errorf("database not initialized")
	}

	var params introMigrateParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("maintenance.intro-migrate-single-file: decode params: %w", err)
		}
	}
	dryRun, err := opmode.ResolveDryRun("maintenance.intro-migrate-single-file", params.DryRun, params.DryRunCamel)
	if err != nil {
		return err
	}
	_, err = p.runIntroMigrateSingleFileCore(ctx, params, introMigrateEnv{
		t6g4Base: t6g4HeadBase(reporter, !dryRun, headT6G4Store{OpsStore: store, deps: p.deps}, headT6G4Writer{store: store}),
	})
	return err
}

// introMigrateSingleFileKind is the native shell (rule R2 item 3), and since
// F5-18h the PARENT of the per-batch children (batch_children.go). HEAD has a
// preview, so a preview run counts and writes nothing (the shared core's own
// preview, run by the parent); a live run writes nothing itself and starts one
// child run per 100 books, one at a time.
func (p *Plugin) introMigrateSingleFileKind(deps t6g4Deps, sched *tasks.Schedule) tasks.Definition {
	return tasks.Task(introMigrateSingleFileKind, tasks.TaskSpec[introMigrateNativeParams, introMigrateResult]{
		Title: "Migrate intro transcripts to single-file books",
		Help:  "Tier 0 of the per-file intro backfill. Copies the book-level intro transcript onto the book's one BookFile row, for the ~33,780 single-file books (75.3% of the library). Zero GPU: it is a copy, not a transcription. Multi-file books are deliberately refused because the book-level transcript does not record which file produced it and the silence-retry path may have used file 2. Previews by default (a preview reports what it would copy and writes nothing); start it in live mode to write. A live run writes nothing itself: it starts one child run per 100 books, one at a time, and each child holds only its own books.",
		// The Effects are HEAD's, unchanged: the executor starts a kind with no
		// declared writes in Live when the mode is omitted (core/internal/executor/
		// start.go:149-152) where a writer kind starts in Preview, and this kind
		// "previews by default". So the declaration stays HEAD's and the parent
		// narrows what it HOLDS to nothing with Subjects; the writes (UpdateBookFile's
		// write-back on book_files and the aggregate recompute: books,
		// metadata_cache, indexes) happen in the children, see introMigrateBatchKind.
		Effects:  tasks.Writes(t6g4Res(ops.ResBookFiles, ops.ResBooks, ops.ResMetadataCache, ops.ResIndexes)...),
		Subjects: batchParentHolds,
		Perms:    taskkit.Scheduled(tasks.Permissions{Start: t6g4StartRequirement(), Manage: taskmanage.Requirement()}, sched),
		// ResumeContinue (HEAD is ResumeRestart with no checkpoint): the parent's
		// cursor, the child in flight and the rolled-up counts are checkpointed
		// (batch_sweep.go), so a restart resumes at the cursor, and the kernel only
		// honours ErrContinueInPlace for a ResumeContinue kind.
		Resume: tasks.ResumeContinue,
		// The batch child is all the sweep enqueues (batch_sweep.go newBatchHost).
		Enqueues:        []tasks.Kind{introMigrateBatchChildKind},
		Priority:        tasks.PriorityLow,
		ConcurrencyKey:  tasks.Key("books.maintenance.intro-migrate-single-file"),
		Timeout:         tasks.MaxTimeout,
		ProgressTimeout: 5 * time.Minute,
		Schedule:        sched,
		Ready:           []tasks.ReadySignal{t6g4SignalMemDB},
		Run: func(rc *tasks.RC, in introMigrateNativeParams) (introMigrateResult, error) {
			if err := t6g4RefuseModeKeys(rc.Kind(), in.t6g4ModeKeys); err != nil {
				return introMigrateResult{}, err
			}
			base, err := t6g4NativeBase(rc, deps, false)
			if err != nil {
				return introMigrateResult{}, err
			}
			if !base.Live {
				// A preview reads only and writes through no writer: the shared core.
				return p.runIntroMigrateSingleFileCore(rc.Context(), introMigrateParams{
					LastBookID: in.LastBookID, Overwrite: in.Overwrite,
				}, introMigrateEnv{t6g4Base: base})
			}
			return p.introMigrateBatchParent(rc, base, in)
		},
	})
}

// runIntroMigrateSingleFileCore is HEAD's body (rule R2 item 1) after the shell
// resolved the store, decoded params and resolved the mode: env.Live is true
// exactly when HEAD's dryRun is false. It reads through env.Store and writes a
// book_file row only through env.Writer.
func (p *Plugin) runIntroMigrateSingleFileCore(ctx context.Context, params introMigrateParams, env introMigrateEnv) (introMigrateResult, error) {
	store := env.Store
	dryRun := !env.Live
	overwrite := params.Overwrite != nil && *params.Overwrite

	log := env.Logger()

	var allIDs []string
	var writer t6g4IntroMigrateWrites = env.Writer
	if params.batch != nil {
		allIDs = params.batch.bookIDs()
	} else {
		var err error
		if allIDs, err = store.ListBookIDs(); err != nil {
			return introMigrateResult{}, fmt.Errorf("list book ids: %w", err)
		}
	}
	startIdx := 0
	if params.LastBookID != "" {
		for i, id := range allIDs {
			if id == params.LastBookID {
				startIdx = i + 1
				break
			}
		}
	}
	total := len(allIDs)
	log.Info("intro-migrate-single-file: starting",
		"dry_run", dryRun, "overwrite", overwrite,
		"total_books", total, "start_index", startIdx)

	if startIdx >= total {
		env.Progress(1, 1, "Done — nothing to migrate")
		return introMigrateResult{DryRun: dryRun, TotalBooks: total, Counts: map[string]int{}}, nil
	}

	pages := chunkIDs(allIDs[startIdx:], introMigratePageSize)

	var mu sync.Mutex
	counts := map[string]int{}
	record := func(reason string, n int) {
		mu.Lock()
		counts[reason] += n
		mu.Unlock()
	}

	// Pages partition the library by book ID into DISJOINT sets, so two workers
	// can never touch the same book_file row. That matters because UpdateBookFile
	// is a read-modify-write with no store-level lock: concurrent writers to the
	// SAME row could interleave. Disjoint partitioning is what makes this safe,
	// per the concurrency rules in CLAUDE.md — do not replace the page split with
	// anything that lets two workers share a book.
	var owners map[string]string // nil outside a batch: every file is in scope
	if params.batch != nil {
		owners = params.batch.fileOwners()
	}
	err := env.Each(ctx, len(pages), t6g4EachOpts{
		Concurrency:   8,
		Reason:        "eight pages at once, HEAD's width: pages partition the library by book ID, so no two workers touch the same book_file row (UpdateBookFile is an unlocked read-modify-write)",
		ProgressTotal: len(pages),
		PureLabel: func(i, t int) string {
			return fmt.Sprintf("Page %d/%d", i+1, t)
		},
	}, func(ctx context.Context, pageIdx int) error {
		for _, id := range pages[pageIdx] {
			select {
			case <-ctx.Done():
				return ctx.Err()
			default:
			}
			w := writer
			if owners != nil {
				w = scopedFileWriter{w: writer, owners: owners, bookID: id}
			}
			reason := t6g4MigrateOneBook(store, w, log, id, dryRun, overwrite)
			record(reason, 1)
		}
		return nil
	})

	mu.Lock()
	snapshot := make(map[string]int, len(counts))
	maps.Copy(snapshot, counts)
	mu.Unlock()

	// Report EVERY bucket, including the zeros: a reader must be able to add the
	// numbers up to the book count and find nothing unaccounted for.
	log.Info("intro-migrate-single-file: complete",
		"dry_run", dryRun,
		"wrote", snapshot[migrateWrote],
		"would_write", snapshot[migrateDryRun],
		"skip_no_book_file_rows", snapshot[migrateNoRows],
		"skip_multi_file_provenance", snapshot[migrateMultiFile],
		"skip_book_has_no_transcript", snapshot[migrateNoTranscript],
		"skip_file_already_has_transcript", snapshot[migrateAlreadyPresent],
		"skip_no_audio_file", snapshot[migrateNoAudio],
		"write_failed", snapshot[migrateWriteFailed],
		"total_books", total)

	verb := "Would migrate"
	n := snapshot[migrateDryRun]
	if !dryRun {
		verb = "Migrated"
		n = snapshot[migrateWrote]
	}
	env.Progress(1, 1, fmt.Sprintf(
		"%s %d single-file books — skipped: %d unlinked, %d multi-file, %d no transcript, %d already done (of %d)",
		verb, n, snapshot[migrateNoRows], snapshot[migrateMultiFile],
		snapshot[migrateNoTranscript], snapshot[migrateAlreadyPresent], total))
	return introMigrateResult{DryRun: dryRun, TotalBooks: total, Counts: snapshot}, err
}

// t6g4IntroMigrateReads is the read surface t6g4MigrateOneBook needs.
type t6g4IntroMigrateReads interface {
	GetBookByID(id string) (*database.Book, error)
	GetBookFiles(bookID string) ([]database.BookFile, error)
}

// t6g4IntroMigrateWrites is the one write t6g4MigrateOneBook makes.
type t6g4IntroMigrateWrites interface {
	UpdateBookFile(id string, file *database.BookFile) error
}

// t6g4MigrateOneBook evaluates and (unless dry-run) performs the tier-0 copy for
// a single book, returning the outcome reason (rule R10 item 1): it reads through
// r and writes only through w, so the core can hand it env.Store and env.Writer.
func t6g4MigrateOneBook(r t6g4IntroMigrateReads, w t6g4IntroMigrateWrites, log interface {
	Info(string, ...any)
	Warn(string, ...any)
}, bookID string, dryRun, overwrite bool) string {
	b, err := r.GetBookByID(bookID)
	if err != nil || b == nil {
		return migrateNoRows
	}

	// GetBookFiles is the Pebble-direct read: it returns FULL rows with
	// IntroTranscription intact. Reading through a memdb path here would hand
	// back a slim row whose transcript is nil, and writing that back would blank
	// the very field this op exists to populate.
	//
	// Row shape is checked BEFORE the transcript on purpose: the ~1,122 zero-row
	// books also lack a transcript, and when both reasons apply the row shape is
	// the actionable one (relink, then transcribe). The original ordering put
	// them all in skip_book_has_no_transcript, which reported
	// skip_no_book_file_rows as 0 and hid the unlinked population entirely.
	files, err := r.GetBookFiles(bookID)
	if err != nil {
		return migrateNoRows
	}
	if len(files) == 0 {
		return migrateNoRows
	}
	if b.IntroTranscription == nil || strings.TrimSpace(*b.IntroTranscription) == "" {
		return migrateNoTranscript
	}

	reason, target := classifyMigrateCandidate(*b, files, overwrite)
	if reason != "" {
		return reason
	}
	if dryRun {
		return migrateDryRun
	}

	applyBookIntroFieldsToFile(target, *b)
	if err := w.UpdateBookFile(target.ID, target); err != nil {
		if errors.Is(err, errBatchOutOfScope) {
			return migrateOutOfScope
		}
		log.Warn("intro-migrate: update failed", "book_id", bookID, "file_id", target.ID, "err", err)
		return migrateWriteFailed
	}
	return migrateWrote
}

// classifyMigrateCandidate decides whether a book is eligible for the tier-0
// copy, and if so which file receives it. It is pure — no store, no clock — so
// the eligibility rules (which are the whole correctness story of this tier)
// are testable directly.
//
// Returns ("", target) when eligible, or (reason, nil) when not.
func classifyMigrateCandidate(b database.Book, files []database.BookFile, overwrite bool) (string, *database.BookFile) {
	var audio []database.BookFile
	for _, f := range files {
		if f.FilePath != "" && transcribableExtSet[strings.ToLower(filepath.Ext(f.FilePath))] {
			audio = append(audio, f)
		}
	}
	switch {
	case len(audio) == 0:
		return migrateNoAudio, nil
	case len(audio) > 1:
		// See the provenance note at the top of this file. Refusing here is the
		// POINT of the tier, not a limitation of it: the book-level transcript
		// does not record which file produced it, and retry2 may have used file 2.
		return migrateMultiFile, nil
	}

	target := audio[0]
	if !overwrite && target.IntroTranscription != nil && strings.TrimSpace(*target.IntroTranscription) != "" {
		return migrateAlreadyPresent, nil
	}
	return "", &target
}

// introMigratedFields is the exact set of BookFile fields this migration is
// permitted to touch. It is declared as data, not just as code, so a test can
// assert reflectively that applyBookIntroFieldsToFile modifies these and
// NOTHING else — the guard against a full-row write-back quietly clobbering an
// unrelated column, which is this repo's dominant data-loss shape.
var introMigratedFields = []string{
	"IntroTranscription",
	"TranscribedTitle",
	"TranscribedAuthor",
	"TranscribedNarrator",
	"TranscribedTranslator",
	"TranscribedCoverArtist",
	"IntroTranscribedAt",
	"TranscribeStatus",
	"TranscribeError",
	"TranscribeAttemptedAt",
	// IntroParse is DERIVED, not copied: the classification of the transcript this
	// migration writes (applyBookIntroFieldsToFile), so the stored parse always
	// describes the stored text. Without it, an overwrite replaced a file's text and
	// left the parse of the old one.
	"IntroParse",
}

// introNotMigratedFields are the BookFile intro-group fields this migration
// deliberately does NOT carry. The per-file op (maintenance.transcribe-file-intros)
// added them as provenance, and each one is a claim the migration cannot back:
//
//   - IntroSourceHash: "these exact bytes, at this hash, produced this
//     transcript". The book-level transcript does not record which file made it
//     (retry2 may have used file 2) or from which bytes, so stamping the file's
//     current hash would assert something nobody verified. It would also make the
//     row a valid donor for identical-hash files and let it pass the stale-write
//     guard. Left empty, a migrated row is a result written before the marker
//     existed, which the per-file op trusts under only_missing and never uses as
//     a donor.
//   - IntroRunOpID: what clear-by-run-id selects on. This migration is not a
//     per-file run, and a run id here would let clearing some other run reach (or
//     orphan) migrated rows. Left empty, no clear_run_id can touch them.
//   - IntroMeta: model, language and clip length of the transcription. The book
//     op's settings at the time are not recorded on the book, so there is nothing
//     truthful to put here.
//   - IntroTimeouts / IntroTimeoutHash / IntroTimeoutRunID / IntroTimeoutAt / IntroTimeoutWorker: how many times the Whisper decoder ran
//     past its deadline on THESE bytes. A migration never ran the decoder, so it
//     has no strikes to carry, and copying a book-level status cannot say
//     which file (or which bytes) caused it. Left zero, the per-file op counts
//     from scratch.
//
// A test fails if a new BookFile intro field is in neither list, and the
// reflective diff test fails if this migration modifies any field in this one.
var introNotMigratedFields = []string{
	"IntroSourceHash",
	"IntroRunOpID",
	"IntroMeta",
	"IntroTimeouts",
	"IntroTimeoutHash",
	"IntroTimeoutRunID",
	"IntroTimeoutWorker",
	"IntroTimeoutAt",
}

// applyBookIntroFieldsToFile copies the ten-field intro-transcription group
// from a Book onto one of its BookFiles and derives the file's IntroParse from the
// copied text (the same derivation maintenance.reparse-file-intros uses). It is the
// ONLY place this migration mutates a BookFile, so the blast radius is one small
// function with a reflective test pinning it.
//
// The parse is derived because the copy REPLACES the file's text (overwrite=true
// targets a file that already has some): a stored parse always describes the stored
// transcript, never an earlier one. With no transcript to copy there is nothing to
// describe and the parse is nil. A non-nil parse is what survives the book_file merge
// (the group is bfPreserveAlways, so a zero value would keep the stored one).
//
// dst must be a FULL Pebble row (from GetBookFiles), never a memdb projection:
// the caller writes dst back wholesale, so every field it does not set must
// already hold the stored value.
func applyBookIntroFieldsToFile(dst *database.BookFile, src database.Book) {
	dst.IntroTranscription = src.IntroTranscription
	dst.TranscribedTitle = src.TranscribedTitle
	dst.TranscribedAuthor = src.TranscribedAuthor
	dst.TranscribedNarrator = src.TranscribedNarrator
	dst.TranscribedTranslator = src.TranscribedTranslator
	dst.TranscribedCoverArtist = src.TranscribedCoverArtist
	dst.IntroTranscribedAt = src.IntroTranscribedAt
	dst.TranscribeStatus = src.TranscribeStatus
	dst.TranscribeError = src.TranscribeError
	dst.TranscribeAttemptedAt = src.TranscribeAttemptedAt
	dst.IntroParse = nil
	if src.IntroTranscription != nil {
		if p := transcribe.ParseClip(*src.IntroTranscription); p.Kind != transcribe.ClipKindNone {
			parse := introParseFromClip(p)
			dst.IntroParse = &parse
		}
	}
}
