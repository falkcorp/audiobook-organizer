// file: internal/plugins/maintenance/relink_unlinked.go
// version: 1.8.5
// guid: c17b493a-8d02-4f65-b9e1-604a8f2371cd
// last-edited: 2026-12-07

// Package maintenance — op maintenance.relink-unlinked-books.
//
// Detects and repairs the library's largest single integrity gap: a Book row
// that exists, whose FilePath RESOLVES on disk, but which owns ZERO book_file
// rows. A whole-library survey on 2026-08-05 found 17,149 of 44,886 books
// (38.2%) in this state.
//
// WHY NO EXISTING OP CATCHES THIS. reconcile.scan flags a book only
// when os.Stat on its path FAILS (reconcile.go). These all stat fine, so it
// walks past every one of them and reports the library healthy.
// maintenance.orphan-book-files-cleanup handles the opposite direction
// (book_file rows with no parent Book), and file-integrity-check needs rows that
// by definition do not exist here.
//
// 🔴 WHY THIS MUST RUN BEFORE regroup-shattered-ai. That producer derives each
// candidate's DurationSec by SUMMING its book_file rows. Its series-guard
// membersAreBookLength — the check that stops distinct novels being merged into
// one book — cannot fire when that sum is zero. 97.5% of the review queue was
// made of zero-file books, so the guard was inert and the queue was built on
// blank evidence. Relinking restores the signal the classifier depends on.
//
// UNLINKED, NOT ORPHANED. Of 4,655 such paths checked on disk, 4,321 resolved to
// a real file, 332 to a directory, and 2 were missing. The remedy is therefore
// to CREATE the missing book_file row, never to delete the book.
//
// DRY RUN BY DEFAULT (owner decision D3). Nothing is written unless the caller
// passes {"apply": true}.
package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/bookfileaudio"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/linkintegrity"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"

	"github.com/falkcorp/audiobook-organizer/pkg/ops"
)

// relinkParams configures the op.
type relinkParams struct {
	// Apply gates every write. False (the default) makes this a pure detector.
	Apply bool `json:"apply"`
	// Limit caps how many books are REPAIRED this run (0 = no cap). Detection
	// always covers the whole library so the reported counts stay honest — a
	// capped run must never look like a clean bill of health.
	Limit int `json:"limit"`
	// IncludeDirectories opts into repairing the directory-shaped cases that
	// linkintegrity.ClassifyDir judged unambiguous. Off by default: the file
	// shape is 93.5% of the population and carries no over-merge risk, so the
	// two are staged separately.
	IncludeDirectories bool `json:"includeDirectories"`
}

// relinkUnlinkedBooksHelp is the def's Description, which the native kind carries
// as its Help.
const relinkUnlinkedBooksHelp = "Finds Book rows that own ZERO book_file rows but whose file_path still resolves on disk, " +
	"and creates the missing book_file row. These books are unlinked, not orphaned — they are unplayable " +
	"and invisible to every duration-dependent check until relinked. reconcile.scan cannot see them because " +
	"it only flags books whose path FAILS to stat. DRY RUN unless {\"apply\": true}."

func (p *Plugin) relinkUnlinkedBooksDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              "maintenance.relink-unlinked-books",
		Preview:         sdk.PreviewSpec{Params: relinkParams{}},
		Liveness:        sdk.LivenessRunItems,
		Plugin:          "maintenance",
		DisplayName:     "Relink unlinked books (detect · repair)",
		Description:     relinkUnlinkedBooksHelp,
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityNormal,
		ConcurrencyKey:  "maintenance.relink-unlinked-books",
		Cancellable:     true,
		Isolate:         false,
		Timeout:         120 * time.Minute,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapFilesRead, sdk.CapLibraryWrite},
		Run:             p.runRelinkUnlinkedBooks,
	}
}

func (p *Plugin) runRelinkUnlinkedBooks(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
	params := relinkParams{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return fmt.Errorf("invalid params: %w", err)
		}
	}
	env := relinkUnlinkedBooksEnv{t6g6Env: t6g6HeadEnv(reporter, params.Apply)}
	// A nil OpsStore leaves the env's store and writer nil (a typed-nil adapter
	// would hide it), so the core's "database not initialized" check still fires.
	if store := p.deps.OpsStore(); store != nil {
		env.Store = store
		env.Writer = store
	}
	return relinkUnlinkedBooksCore(ctx, params, env)
}

// relinkUnlinkedBooksKind is rule R3's kind for the def above.
const relinkUnlinkedBooksKind = tasks.Kind("books.maintenance.relink-unlinked-books")

// relinkUnlinkedBooksStore is the reads the detection and the repair's re-check make.
type relinkUnlinkedBooksStore interface {
	ListBookIDs() ([]string, error)
	GetBookByID(id string) (*database.Book, error)
	GetBookFiles(bookID string) ([]database.BookFile, error)
}

// relinkUnlinkedBooksWriter is the two additive writes the repair makes.
type relinkUnlinkedBooksWriter interface {
	bookFileCreator
	bookFileBatchCreator
}

// relinkUnlinkedBooksLinker is the folderRelinker relinkOne takes: its reads from
// the store, its writes from the writer.
type relinkUnlinkedBooksLinker struct {
	relinkUnlinkedBooksStore
	relinkUnlinkedBooksWriter
}

// relinkUnlinkedBooksEnv is what the core takes from its shell.
type relinkUnlinkedBooksEnv struct {
	t6g6Env
	Store  relinkUnlinkedBooksStore
	Writer relinkUnlinkedBooksWriter
}

// relinkUnlinkedBooksParallelism is the op's concurrency: the read-only os.Stat
// sweep ran on registry.RunItems at runtime.NumCPU(); the repair is a single
// sequential pass after it.
func relinkUnlinkedBooksParallelism() tasks.Parallelism {
	return tasks.CPU()
}

// relinkUnlinkedBooksNative is the native kind. Preview is the detector HEAD's
// apply=false was; Live creates the missing rows.
func (p *Plugin) relinkUnlinkedBooksNative(deps t6g6Deps, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	c := t6g6Common(relinkUnlinkedBooksKind, sched)
	c.Title = "Relink unlinked books (detect · repair)"
	c.Help = relinkUnlinkedBooksHelp
	// HEAD declared no Writes. The repair creates book_file rows and the batch
	// create recomputes the owning book's aggregates, so both are declared.
	// The shared fileRow of kinds_resources.go: a book_file row write also
	// recomputes the owning book (books, metadata_cache, indexes).
	c.Effects = tasks.Writes(tasks.Res("books", string(ops.ResBookFiles)), tasks.Res("books", string(ops.ResBooks)), tasks.Res("books", string(ops.ResMetadataCache)), tasks.Res("books", string(ops.ResIndexes)))
	// FromZero after a restart: relinkOne re-checks that the book owns no rows and
	// writes a directory's rows in one batch, so books already relinked are skipped.
	c.Resume = tasks.ResumeFromZero
	c.Priority = tasks.PriorityNormal
	c.ConcurrencyKey = tasks.Key("books.maintenance.relink-unlinked-books")
	c.Timeout = 120 * time.Minute
	return tasks.Task(relinkUnlinkedBooksKind, tasks.TaskSpec[json.RawMessage, struct{}]{
		Common: c,
		Run: func(rc *tasks.RC, raw json.RawMessage) (struct{}, error) {
			in, err := t6g6DecodeNative[relinkNativeParams](relinkUnlinkedBooksKind, raw)
			if err != nil {
				return struct{}{}, err
			}
			live := rc.Mode() == tasks.ModeLive
			params := relinkParams{Apply: live, Limit: in.Limit, IncludeDirectories: in.IncludeDirectories}
			env := relinkUnlinkedBooksEnv{t6g6Env: t6g6NativeEnv(rc)}
			if deps.Store != nil {
				env.Store = deps.Store
			}
			if live {
				w, err := t6g6NewWriter(relinkUnlinkedBooksKind, deps, rc)
				if err != nil {
					return struct{}{}, err
				}
				env.Writer = w
			}
			return struct{}{}, relinkUnlinkedBooksCore(rc.Context(), params, env)
		},
	})
}

// relinkNativeParams are the native run's params: HEAD's without Apply, which
// the run's mode decides.
type relinkNativeParams struct {
	Limit              int  `json:"limit,omitempty"`
	IncludeDirectories bool `json:"includeDirectories,omitempty"`
}

// relinkUnlinkedBooksCore is the body of runRelinkUnlinkedBooks.
func relinkUnlinkedBooksCore(ctx context.Context, params relinkParams, env relinkUnlinkedBooksEnv) error {
	store := env.Store
	if store == nil {
		return fmt.Errorf("database not initialized")
	}

	env.Progress(0, 0, "Phase 1/2: enumerating library…")
	ids, err := store.ListBookIDs()
	if err != nil {
		return fmt.Errorf("ListBookIDs: %w", err)
	}

	// CONCURRENCY (CLAUDE.md mandate): a serial os.Stat sweep over 44,886 books on
	// network/ZFS storage is precisely the hotspot shape that hung dedup.full-scan
	// for 3+ hours on one core (2026-07-05 audit). Detection is read-only, so fan
	// it across a bounded pool; the per-book results are collected under a mutex
	// and every WRITE happens single-threaded afterwards, so two workers can never
	// touch the same row.
	var mu sync.Mutex
	findings := make([]linkintegrity.Finding, 0, 1024)
	var examined, skipped int

	scanErr := env.Items(ctx, relinkUnlinkedBooksParallelism(), len(ids), t6g6ItemsOptions{
		Collect:       true,
		ProgressTotal: len(ids),
		PureLabel: func(i, total int) string {
			return fmt.Sprintf("Phase 1/2: checking book %d/%d…", i+1, total)
		},
	}, func(ctx context.Context, idx int) error {
		id := ids[idx]
		b, err := store.GetBookByID(id)
		if err != nil || b == nil {
			mu.Lock()
			skipped++
			mu.Unlock()
			return nil // non-fatal: a book that vanished mid-scan
		}
		files, ferr := store.GetBookFiles(id)
		if ferr != nil {
			mu.Lock()
			skipped++
			mu.Unlock()
			return nil
		}
		mu.Lock()
		examined++
		mu.Unlock()

		if len(files) > 0 {
			return nil // healthy — already linked
		}
		path := strings.TrimSpace(b.FilePath)
		if path == "" {
			return nil // nothing to resolve; not this op's problem
		}

		f := classifyUnlinked(b, path)
		mu.Lock()
		findings = append(findings, f)
		mu.Unlock()
		return nil
	})
	if scanErr != nil {
		return fmt.Errorf("library scan: %w", scanErr)
	}

	// Deterministic order so two dry runs diff cleanly and a capped repair run
	// always picks the same prefix.
	sortFindingsByID(findings)

	phase := linkintegrity.PhaseResult{
		Name:     "unlinked-books",
		Examined: len(findings),
		Applied:  params.Apply,
		Findings: findings,
	}

	// ── Phase 2: repair (only with apply) ───────────────────────────────────
	repaired, repairErrs := 0, 0
	if params.Apply {
		env.Progress(len(ids), len(ids)+1, "Phase 2/2: creating book_file rows…")
		for i := range findings {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if params.Limit > 0 && repaired >= params.Limit {
				break
			}
			f := findings[i]
			if f.Action != linkintegrity.DispositionLink {
				continue
			}
			if f.Shape == linkintegrity.ShapeDirectory && !params.IncludeDirectories {
				continue
			}
			n, err := relinkOne(relinkUnlinkedBooksLinker{store, env.Writer}, f)
			if err != nil {
				env.Log(slog.LevelWarn,
					fmt.Sprintf("relink %s (%s): %v", f.BookID, f.FilePath, err))
				repairErrs++
				continue
			}
			if n > 0 {
				repaired++
			}
		}
	}

	// Every finding is accounted for: linked, or left for review/report.
	phase.Actioned = repaired
	phase.Errors = repairErrs
	phase.Skipped = len(findings) - repaired - repairErrs

	report := linkintegrity.Report{
		LibraryTotal: len(ids),
		DryRun:       !params.Apply,
		Phases:       []linkintegrity.PhaseResult{phase},
	}

	// RECONCILE: tie every book back to the library total, mirroring the existing
	// producers. A scan that silently lost books must be visible, not inferred.
	env.Log(slog.LevelInfo, fmt.Sprintf(
		"RECONCILE: library=%d examined=%d scan-skipped=%d unlinked=%d",
		len(ids), examined, skipped, len(findings)))
	env.Log(slog.LevelInfo, report.Summary())
	env.Progress(len(ids)+1, len(ids)+1, strings.TrimSpace(report.Summary()))

	if bad := report.UnreconciledPhases(); len(bad) > 0 {
		return fmt.Errorf("phase(s) did not reconcile: %s", strings.Join(bad, ", "))
	}
	return nil
}

// classifyUnlinked resolves one unlinked book's FilePath on disk and decides what
// should happen to it. Read-only.
func classifyUnlinked(b *database.Book, path string) linkintegrity.Finding {
	f := linkintegrity.Finding{
		BookID:   b.ID,
		Title:    b.Title,
		FilePath: path,
	}
	st, err := os.Stat(path)
	switch {
	case err != nil:
		// Owner decision D4: report only. An offline mount is indistinguishable
		// from deleted audio, and reconcile.scan already owns this case.
		f.Shape = linkintegrity.ShapeMissing
		f.Action = linkintegrity.DispositionReportOnly
		f.Reason = "file_path does not resolve on disk — could be deleted audio or an offline mount; reconcile.scan owns this case"
		return f

	case st.IsDir():
		f.Shape = linkintegrity.ShapeDirectory
		names, subdirs := readDirNames(path)
		// Durations of the folder's files are unknown without probing each one,
		// which a whole-library scan cannot afford. ClassifyDir treats absent
		// durations as "refuse to auto-link", which is the safe direction: a
		// multi-file folder goes to review rather than being guessed at.
		v := linkintegrity.ClassifyDir(names, subdirs, nil)
		f.AudioFileCount = v.AudioCount
		f.SubdirCount = subdirs
		f.Reason = v.Reason
		if v.OneBook {
			f.Action = linkintegrity.DispositionLink
		} else {
			f.Action = linkintegrity.DispositionReview
		}
		return f

	default:
		f.Shape = linkintegrity.ShapeFile
		f.Action = linkintegrity.DispositionLink
		f.Reason = fmt.Sprintf("file_path resolves to a %d-byte audio file but the book owns no book_file row", st.Size())
		return f
	}
}

// readDirNames returns the immediate entry names of a directory plus how many of
// them are themselves directories. Errors degrade to empty, which ClassifyDir
// reads as "no audio" and therefore routes to review.
func readDirNames(dir string) (names []string, subdirs int) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, 0
	}
	names = make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
		if e.IsDir() {
			subdirs++
		}
	}
	return names, subdirs
}

// relinkOne creates the missing book_file row(s) for one finding and returns how
// many it created.
//
// 🔴 DATA-LOSS SAFETY. This op NEVER touches the Book row. This repo's dominant
// incident class is write-back wipes (a bare UpdateBook clearing
// AcoustIDFingerprint / Author / Series), and the defence here is structural:
// there is no UpdateBook call in this file at all. The only write is
// CreateBookFile, which is additive.
//
// Duration is seeded from the Book's own snapshot rather than probed. For the
// file shape the book owns exactly one file, so Book.Duration IS that file's
// runtime — and seeding it is the entire point, since a zero duration leaves the
// regroup series-guard just as inert as before. It is passed through
// NormalizeDurationSec because ~1.9% of historical rows stored milliseconds, and
// a 1000x-inflated value would read as book-length to that guard.
func relinkOne(store folderRelinker, f linkintegrity.Finding) (int, error) {
	b, err := store.GetBookByID(f.BookID)
	if err != nil {
		return 0, fmt.Errorf("refetch book: %w", err)
	}
	if b == nil {
		return 0, nil // vanished since detection — not an error
	}
	// Re-check under the write path: a concurrent import may have linked it
	// between detection and repair. Never create a second row for a file that is
	// already owned.
	existing, err := store.GetBookFiles(f.BookID)
	if err != nil {
		return 0, fmt.Errorf("recheck files: %w", err)
	}
	if len(existing) > 0 {
		return 0, nil
	}

	switch f.Shape {
	case linkintegrity.ShapeFile:
		// Book.Duration is a nullable snapshot; a nil one simply seeds 0 and lets
		// maintenance.duration-backfill fill it in later.
		dur := 0
		if b.Duration != nil {
			dur = *b.Duration
		}
		if err := createBookFileFor(store, b, f.FilePath, dur, 1); err != nil {
			return 0, err
		}
		return 1, nil

	case linkintegrity.ShapeDirectory:
		names, _ := readDirNames(f.FilePath)
		audio := make([]string, 0, len(names))
		for _, n := range names {
			if linkintegrity.IsAudioFile(n) {
				audio = append(audio, n)
			}
		}
		if len(audio) == 0 {
			return 0, nil
		}
		sort.Strings(audio)
		// Build every row first, then write them in ONE batch.
		//
		// This loop used to call createBookFileFor per file, and each of those
		// recomputed the book's aggregates — which re-reads the book's entire file
		// set, so an N-file book cost 1+2+...+N reads. Production log attribution
		// measured this exact loop at 92.1% of all attributed recomputes, by a wide
		// margin the largest single source. BatchCreateBookFiles recomputes once.
		//
		// Creating (not upserting) is correct here because relinkOne has already
		// re-read GetBookFiles under the write path above and returned early if the
		// book owned any row, so there is nothing to match against.
		bfs := make([]*database.BookFile, 0, len(audio))
		for i, n := range audio {
			// Per-file duration is unknown here, so pass 0 and let
			// buildBookFileFor read it from the file's header. Seeding the
			// BOOK's total onto every track would be actively wrong (it would
			// multiply the runtime by the track count).
			bfs = append(bfs, buildBookFileFor(b, filepath.Join(f.FilePath, n), 0, i+1))
		}
		if err := store.BatchCreateBookFiles(bfs); err != nil {
			// The batch is atomic, so nothing was written: report 0, not len(bfs).
			// The old per-file loop could report a partial count here; it no longer
			// can, because a partial state can no longer exist.
			return 0, fmt.Errorf("BatchCreateBookFiles for book %s: %w", b.ID, err)
		}
		return len(bfs), nil
	}
	return 0, nil
}

// createBookFileFor inserts one book_file row. Fields are limited to what can be
// known without probing the file; everything else is left for the existing
// backfill ops, which are idempotent.
func createBookFileFor(store bookFileCreator, b *database.Book, path string, durationSec, track int) error {
	if err := store.CreateBookFile(buildBookFileFor(b, path, durationSec, track)); err != nil {
		return fmt.Errorf("CreateBookFile %q: %w", path, err)
	}
	return nil
}

// buildBookFileFor constructs the row createBookFileFor writes, without writing
// it. Split out so a caller creating several rows for one book can build them all
// and write them in a single batch — one aggregate recompute instead of one per
// row. Does no store I/O; the only side effect is the os.Stat for FileSize.
func buildBookFileFor(b *database.Book, path string, durationSec, track int) *database.BookFile {
	var size int64
	if st, err := os.Stat(path); err == nil {
		size = st.Size()
	} else {
		// Do NOT leave this silent. RecomputeBookAggregates only sums files with
		// FileSize > 0, and its partial-data guard fires only when NO file has a
		// size. So one successful stat among ten failures is the dangerous case:
		// the guard does not fire, and the book's FileSize is overwritten with a
		// badly understated total, with no warning at any layer. On this library's
		// NFS-backed layout a permission change, an offline mount, or a file
		// removed between readDirNames and here all reach this branch.
		slog.Warn("relink: stat failed; row will carry FileSize=0 and understate the book's total",
			"book_id", b.ID, "path", path, "error", err)
	}
	bf := &database.BookFile{
		BookID:           b.ID,
		FilePath:         path,
		OriginalFilename: filepath.Base(path),
		TrackNumber:      track,
		FileSize:         size,
		Format:           strings.TrimPrefix(strings.ToLower(filepath.Ext(path)), "."),
	}
	if d := database.NormalizeDurationSec(size, durationSec); d > 0 {
		_ = bf.SetMeasuredDuration(d) // cannot fail: d > 0
	}
	// No caller-supplied duration (the multi-track batch passes 0): read this
	// file's header rather than write a readable file with Duration 0, which
	// ABS, summing row durations, shows as a "0" book. Every caller runs in
	// a RunItems worker pool, so the probe is not serialized over the library.
	bookfileaudio.EnsureDuration(bf, bookfileaudio.Known{}, nil)
	return bf
}

// sortFindingsByID keeps output deterministic across runs.
func sortFindingsByID(f []linkintegrity.Finding) {
	sort.SliceStable(f, func(i, j int) bool { return f[i].BookID < f[j].BookID })
}
