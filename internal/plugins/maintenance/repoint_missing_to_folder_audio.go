// file: internal/plugins/maintenance/repoint_missing_to_folder_audio.go
// guid: 5169412c-6469-4f70-9073-b544025dd08e

// Package maintenance — maintenance.repoint-missing-to-folder-audio.
//
// WHY: about 7,000 ABS-visible books (database.ABSLibraryFilter) read
// duration 0 because their active book_file rows point at audio that is no
// longer on disk. The usual shape is a chapter-split book whose chapters were
// later consolidated into one file in the same folder:
//
//	row says   …/Eldest/Eldest/Eldest - 330.mp3   (gone; 330 such rows)
//	folder has …/Eldest/Eldest/Eldest.m4b         (one file)
//
// The rows still say Missing=false (the stored flag only changes when a scan
// or repair notices; the files API's file_exists was !Missing until
// 2026-10-05 and now stats), and ABS sums the per-file durations, so the book
// reads 0. maintenance.missing-file-repoint cannot reach these: it derives a
// target from the row's own name (track-slash shape) or from a single-file
// book's path with an exact size match, and a consolidated file matches
// neither. This op looks at what is ACTUALLY in the book's folder instead.
//
// Per book (owner decision 2026-09-25, "Repoint to the real file"):
//
//  1. Stat every active (Missing=false) row. Only os.IsNotExist is "missing".
//  2. Pick the book's folder: the one existing directory of its missing rows,
//     else book.file_path (a directory, or the directory of a file). It must
//     lie under the library root and outside every iTunes root.
//  3. List the audio files in that folder (non-recursive) and drop every file
//     another live book already references (BookFilesAtPath for rows,
//     LiveBookIDsAtPath for books that own a file through book.file_path) and
//     every file this book's own rows already point at.
//  4. Decide:
//     - consolidated: every active row is missing, and the folder holds exactly
//     one unowned audio file whose size is plausible for the rows' total
//     size. ONE row (the first by disc, track, path) is repointed to the file;
//     the others are marked Missing=true.
//     - size-match: every missing row has exactly one unowned file of exactly
//     its recorded size, and no two rows share a file. Each row is
//     repointed; nothing else changes.
//     - ambiguous: anything else, with a reason. Nothing is written.
//  5. Fill the repointed rows' Duration with bookfileaudio.EnsureDuration (a
//     bounded header read, no decode), then write the book's rows in ONE
//     UpdateBookFiles call, which recomputes the book's aggregates.
//
// SUPERSEDED ROWS: the book_file model has no "superseded" field. A row that no
// longer describes a file on disk is represented the same way
// maintenance.mark-missing-files represents it: Missing=true, every other field
// untouched. Rows are NEVER deleted.
//
// OWN PATH (2026-12-22). Until 2026-09-05 (13a592164) organize moved a
// single-file book on disk and wrote book.file_path, but not the book_file row.
// The scanner stops at a book that already has rows, so about 2,600 live books
// kept one dead row while their audio sat at their own path. Step 0, for EVERY
// live book (not only the ones ABS lists) and whatever the row's Missing flag:
// a book with exactly one row, whose file is gone, and whose file_path is an
// audio file on disk gets that row pointed at file_path (decision own-path).
// The book's own path is the evidence, so no folder is searched. Refused when
// ANY other book -- live, trashed or gone -- has a row at that file, when
// another live book has the same file_path, or when a recorded size is more
// than rfOwnPathSizeTolerance off (a re-tag changes the size a little; more
// is a different file). A book with several rows is never decided here:
// clearing one of them would add its length to the others'.
//
// Guards, each a reason in the report:
//   - folder-shared-with-other-book: the folder holds audio another live book
//     references. A lone unowned file beside another book's chapters is a
//     stray (a 284 KB "53.mp3" beside "Core Construction - NN.mp3" on prod),
//     not the consolidation of this book.
//   - size-implausible / size-unverifiable: the one candidate's size is far
//     from the missing rows' total, or no row recorded a size.
//   - superseded-rows-carry-duration: a row that would be marked missing has a
//     known duration. ABS sums EVERY row including missing ones, and
//     database.ComputeBookRuntime counts a missing row with no content twin, so
//     the book would read the chapters' time PLUS the consolidated file's.
//   - target-collision: two books plan the same target. Decided in a serial
//     pass over every book's plan, so the outcome never depends on scheduling.
//   - itunes-path: a row, folder or target under an iTunes root is never
//     written (books/itunes/** is the live iTunes library).
//   - itunes-path-unmappable: a repointed row carries an iTunes link, and the
//     configured library -> iTunes path mapping (metafetch.ComputeITunesPath,
//     the one organize, path-reconcile and recompute-itunes-paths use) gives
//     no path for its new file. An empty or guessed itunes_path is never
//     written.
//
// ITUNES-LINKED ROWS (owner decision 2026-09-25, "Repoint + fix iTunes path"):
// a repointed row that carries an iTunes link (itunes_path or a persistent ID)
// gets itunes_path rewritten to its NEW file's mapped path; the persistent ID
// is kept, so the same iTunes track now points at the new file. Only repointed
// rows change: a consolidation's superseded rows (Missing=true) keep their
// itunes_path and PID, and a row with no link is not given one. After a book
// with a changed itunes_path is written it is enqueued for iTunes write-back,
// whose batcher emits a location update for every PID whose itunes_path
// differs from the ITL's current location. The book-level itunes_sync_status
// "dirty" value is NOT set: nothing reads it (GetITunesDirtyBooks has no
// production caller), so the enqueue is the only thing that moves the track.
//
// CONCURRENCY: three phases, like missing-file-repoint. (1) a parallel stat of
// every scoped book's active rows; (2) a parallel per-book plan (directory
// listing, ownership lookups, header probe), read-only; a serial collision
// pass; (3) a parallel per-book write. Items are books, targets are disjoint
// after the collision pass, so no two workers ever touch the same row or file.
package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/booklock"

	"github.com/falkcorp/audiobook-organizer/internal/bookfileaudio"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/linkintegrity"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/maintenance/resources"
	"github.com/falkcorp/audiobook-organizer/internal/mediainfo"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
	"github.com/falkcorp/mediacore/library"
	"github.com/falkcorp/mediacore/tasks"
)

const (
	rfOpName = "repoint-missing-to-folder-audio"

	// rfStatWorkers matches the stat sweeps of the other missing-file ops.
	rfStatWorkers = missingFileStatConcurrency
	// rfPlanWorkers bounds the per-book plan: a directory listing, a few index
	// lookups and one header probe per book. Header probes spawn ffprobe, so
	// this stays well below the stat pool.
	rfPlanWorkers = 4
	// rfWriteWorkers bounds the write phase, one book per item.
	rfWriteWorkers = 4

	// rfSizeRatioMin / rfSizeRatioMax bound candidate size ÷ the missing rows'
	// total recorded size for a consolidation. Wide on purpose: a re-encode
	// from 128 kbps mp3 chapters to a 64 kbps m4b halves the bytes. A stray
	// chapter beside the book is orders of magnitude outside it.
	rfSizeRatioMin = 0.2
	rfSizeRatioMax = 5.0

	// rfOwnPathSizeTolerance is how far the file at a book's own path may be
	// from the row's recorded size, as a fraction of the recorded size.
	rfOwnPathSizeTolerance = 0.01

	// rfMaxChangesPerBook caps the per-row changes listed in the op result;
	// the TSV report carries every row.
	rfMaxChangesPerBook = 20

	rfDecisionConsolidated = "consolidated"
	rfDecisionSizeMatch    = "size-match"
	rfDecisionOwnPath      = "own-path"
	rfDecisionAmbiguous    = "ambiguous"

	rfActionRepoint     = "repoint"
	rfActionMarkMissing = "mark-missing"

	rfOutcomeApplied = "applied"
	rfOutcomeChanged = "changed_since_plan"
	rfOutcomeFailed  = "failed"
	rfOutcomeSkipped = "not_attempted"
)

// rfStatParallelism, rfPlanParallelism and rfWriteParallelism are the three
// pools of the op, as HEAD's registry.RunItems calls sized them (RunItems
// defaults to ONE worker, so each is set explicitly). The stat sweep is
// filesystem-I/O bound; the plan is read-only apart from a header probe per
// target that spawns ffprobe, so it stays well below the stat pool; the write
// phase is one book per item, and after the serial collision pass no two books
// share a target or a row.
func rfStatParallelism() tasks.Parallelism {
	return tasks.Fixed(rfStatWorkers, "filesystem-I/O bound (a stat per active row), so sized above NumCPU; each worker writes only its own book's verdict")
}

func rfPlanParallelism() tasks.Parallelism {
	return tasks.Fixed(rfPlanWorkers, "each book's plan reads a directory, a few index rows and one ffprobe header per target, so it stays well below the stat pool; the plan is read-only and each worker writes only its own result slot")
}

func rfWriteParallelism() tasks.Parallelism {
	return tasks.Fixed(rfWriteWorkers, "one book per item, written by one worker: after the serial collision pass no two books plan the same target or row")
}

type rfParams struct {
	// DryRun defaults to TRUE. dry_run is accepted as an alias; both present
	// and disagreeing is an error (same contract as duration-backfill).
	DryRun      *bool `json:"dryRun,omitempty"`
	DryRunSnake *bool `json:"dry_run,omitempty"`
	// BookIDs limits the run to these books (still subject to the
	// primary + organized scope). bookIds is accepted as an alias.
	BookIDs      []string `json:"book_ids,omitempty"`
	BookIDsCamel []string `json:"bookIds,omitempty"`
	// Limit caps how many books with missing rows are planned (and, on apply,
	// written), taking the lowest book IDs first so a re-run is stable.
	// 0 = no cap.
	Limit int `json:"limit,omitempty"`
	// ReportPath overrides where the per-row TSV lands.
	ReportPath string `json:"reportPath,omitempty"`
}

// validate is the check both shells make before any store read or writer.
func (p rfParams) validate() error {
	if p.Limit < 0 {
		return fmt.Errorf("%s: limit must be >= 0", rfOpName)
	}
	return nil
}

func (p rfParams) bookIDs() []string {
	seen := map[string]bool{}
	var out []string
	for _, id := range append(append([]string(nil), p.BookIDs...), p.BookIDsCamel...) {
		id = strings.TrimSpace(id)
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// rfChange is one row this op changes (or would change).
type rfChange struct {
	FileID  string `json:"file_id"`
	Action  string `json:"action"`
	OldPath string `json:"old_path"`
	NewPath string `json:"new_path,omitempty"`
	// OldITunesPath / NewITunesPath are set only on a repointed row that
	// carries an iTunes link: the itunes_path it had and the one written.
	OldITunesPath string `json:"old_itunes_path,omitempty"`
	NewITunesPath string `json:"new_itunes_path,omitempty"`
}

// rfBookResult is one book's decision, in the op result's "books" list.
type rfBookResult struct {
	BookID   string `json:"book_id"`
	Title    string `json:"title,omitempty"`
	Decision string `json:"decision"`
	Reason   string `json:"reason"`
	Folder   string `json:"folder,omitempty"`
	// ActiveRows / MissingRows count the book's Missing=false rows and those
	// of them whose file is gone.
	ActiveRows  int `json:"active_rows"`
	MissingRows int `json:"missing_rows"`
	// Candidates are the unowned audio files the decision was made over.
	// Candidates lists up to rfMaxChangesPerBook of them; CandidateCount is
	// the total.
	Candidates     []string `json:"candidates,omitempty"`
	CandidateCount int      `json:"candidate_count,omitempty"`
	// SizeRatio is candidate size ÷ the missing rows' total recorded size
	// (consolidation only), so the plausibility band can be tuned.
	SizeRatio float64 `json:"size_ratio,omitempty"`
	// NewPaths are the files the book's rows now point at.
	NewPaths []string `json:"new_paths,omitempty"`
	// DurationSec is the summed duration of the repointed files as probed
	// (0 when the header gave no real duration); DurationSource says where
	// EnsureDuration took it from.
	DurationSec    int    `json:"duration_sec,omitempty"`
	DurationSource string `json:"duration_source,omitempty"`
	// Changes lists up to rfMaxChangesPerBook rows; ChangeCount is the total.
	Changes     []rfChange `json:"changes,omitempty"`
	ChangeCount int        `json:"change_count,omitempty"`
	// Detail explains an ambiguous decision (which file, which row).
	Detail  string `json:"detail,omitempty"`
	Outcome string `json:"outcome,omitempty"`
	// Error is set only when an apply of this book failed or was skipped.
	Error string `json:"error,omitempty"`

	// plan is the full write plan; not serialized.
	plan *rfPlan
}

type rfReport struct {
	DryRun bool `json:"dry_run"`
	// ScopedBooks is how many primary + organized books were examined;
	// BooksWithMissing how many had at least one active row whose file is gone;
	// Planned how many of those were decided (Limit may cap it).
	ScopedBooks int `json:"scoped_books"`
	// OwnPathBooks is how many live books, ABS-listed or not, have one dead
	// row and an audio file at their own path. Those ABS does not list, or
	// whose row is already flagged missing, are counted here only.
	OwnPathBooks      int            `json:"own_path_books"`
	BooksWithMissing  int            `json:"books_with_missing"`
	Planned           int            `json:"planned"`
	CappedAt          int            `json:"capped_at,omitempty"`
	ByDecision        map[string]int `json:"by_decision"`
	ByReason          map[string]int `json:"by_reason"`
	ByOutcome         map[string]int `json:"by_outcome,omitempty"`
	RowsRepointed     int            `json:"rows_repointed"`
	RowsMarkedMissing int            `json:"rows_marked_missing"`
	// OutOfScope lists requested book_ids that are neither live primary +
	// organized books nor own-path books, so a book_ids run that plans nothing says why.
	OutOfScope []string       `json:"out_of_scope,omitempty"`
	ReportPath string         `json:"report_path,omitempty"`
	Aborted    string         `json:"aborted,omitempty"`
	Books      []rfBookResult `json:"books"`
}

func (r *rfReport) summary() string {
	mode := "DRY RUN"
	if !r.DryRun {
		mode = "APPLIED"
	}
	s := fmt.Sprintf("%s scoped=%d with_missing=%d planned=%d decisions=%v reasons=%v outcomes=%v repointed=%d marked_missing=%d",
		mode, r.ScopedBooks, r.BooksWithMissing, r.Planned, r.ByDecision, r.ByReason, r.ByOutcome,
		r.RowsRepointed, r.RowsMarkedMissing)
	if r.Aborted != "" {
		s += " ABORTED: " + r.Aborted
	}
	return s
}

// rfPlan is what the write phase does to one book.
type rfPlan struct {
	// Repoints maps a row ID to its new path. Consolidation fills one entry.
	Repoints map[string]string
	// OldPaths maps each planned row ID to the path the plan saw, so the
	// write can refuse a row that changed since.
	OldPaths map[string]string
	// MarkMissing are rows to flag Missing=true (consolidation only).
	MarkMissing []string
	// ResetContent is true when the repointed row's bytes are a DIFFERENT
	// file (consolidation with a size change): every field that describes the
	// old bytes is cleared before the duration is filled.
	ResetContent bool
	// OwnPath is the own-path decision: the row's Missing flag is cleared, and
	// the fields about the file's origin survive a content reset, because the
	// file is the row's own file after a move and a re-tag.
	OwnPath bool
	// WasMissing is each planned row's Missing flag as the plan saw it.
	WasMissing map[string]bool
	// Probes holds the header read of each target, keyed by path, with what
	// the read decided about the target's duration (see rfProbe).
	Probes map[string]rfProbe
	// ITunesNew maps a repointed, iTunes-linked row ID to the itunes_path
	// written with it (never ""). ITunesOld holds that row's itunes_path and
	// persistent ID as planned, so the write can refuse a row an iTunes
	// import touched since.
	ITunesNew map[string]string
	ITunesOld map[string]rfITunesLink
}

// rfITunesLink is a row's iTunes link as the plan saw it.
type rfITunesLink struct {
	Path string
	PID  string
}

func (l rfITunesLink) linked() bool { return l.Path != "" || l.PID != "" }

// rfStore is the narrow store HEAD's shell hands the core: every read, and the
// one write. Every method is on database.Store, so a Store-embedding decorator
// satisfies it.
type rfStore interface {
	rfReads
	rfWriter
}

// rfReads is every read the op makes.
type rfReads interface {
	GetAllBookFilesCore() ([]database.BookFileCore, error)
	GetAllBooksCore(limit, offset int) ([]database.BookCore, error)
	GetBookFiles(bookID string) ([]database.BookFile, error)
	BookFilesAtPath(path string) ([]database.BookFile, error)
	LiveBookIDsAtPath(path string) ([]string, error)
	GetBookByID(id string) (*database.Book, error)
	// BookAtPathIndexBuilt must be true before asking LiveBookIDsAtPath per
	// item: until the index is built each call scans every book row.
	BookAtPathIndexBuilt() (bool, error)
}

// rfWriter is the op's one write: a book's rows in a single call, which
// recomputes the book's aggregates once after the last row.
type rfWriter interface {
	UpdateBookFiles(ctx context.Context, files []*database.BookFile, afterRow func(i int, applied bool)) (int, error)
}

// rfCoreEnv is what the core takes from its shell: reads through Reads, the one
// write through Writer, everything else through the hooks of t6g7Env.
type rfCoreEnv struct {
	t6g7Env
	Reads rfReads
	// Writer is nil unless the run is live: a dry run plans on reads and never
	// builds a writer.
	Writer rfWriter
	// Queue is the operation queue the apply checks for a running library scan.
	// nil is "cannot verify" and refuses the apply.
	Queue         OpQueueReader
	RootDir       string
	ITunesRoots   []string
	ITunesPathFor func(string) string
	// ProbeLog receives the plan-time probe's log lines (see planProbeLog).
	ProbeLog logger.LevelLogger
}

// rfPlanEnv is the read-only slice of the env the per-book planner needs.
type rfPlanEnv struct {
	store       rfReads
	rootDir     string
	itunesRoots []string
	// itunesPathFor maps a library file path to the iTunes location recorded
	// in itunes_path, or "" when no mapping covers it. nil means no mapping.
	itunesPathFor func(string) string
	// dryRun only changes how loudly the plan-time probe logs (see planProbeLog).
	dryRun bool
	// probeLog: nil is durLog in a dry run, bookfileaudio's own logger otherwise.
	probeLog logger.LevelLogger
}

func (e rfCoreEnv) planEnv() rfPlanEnv {
	return rfPlanEnv{store: e.Reads, rootDir: e.RootDir, itunesRoots: e.ITunesRoots,
		itunesPathFor: e.ITunesPathFor, dryRun: !e.Live, probeLog: e.ProbeLog}
}

// demotedWarnLog is a logger whose Warn goes to Debug. bookfileaudio checks
// DemotesWarn so a demoted line does not use up the once-per-cause warning.
type demotedWarnLog struct{ logger.LevelLogger }

func (d demotedWarnLog) Warn(msg string, args ...any) { d.LevelLogger.Debug(msg, args...) }
func (demotedWarnLog) DemotesWarn() bool              { return true }

// planProbeLog is the logger for the plan-time header reads. A dry run (the
// default mode) probes every target of every affected book and a failure is the
// same line whether or not anything will be written, so it logs at Debug there:
// a dry run over a library with ffprobe missing or a bad mount would otherwise
// be one Warn per target. In a real run the plan-time read is the only place
// the failure is logged (the apply replays it), so it keeps Warn.
func (env rfPlanEnv) planProbeLog() logger.LevelLogger {
	base := env.probeLog
	if base == nil && env.dryRun {
		base = durLog
	}
	if base != nil && env.dryRun {
		return demotedWarnLog{base}
	}
	return base
}

// rfKind is rule R3's kind for the def below.
const rfKind = tasks.Kind("books.maintenance.repoint-missing-to-folder-audio")

// rfHelp is the def's Description, which the native kind carries as its Help.
const rfHelp = "Points a live book's one dead book_file row at the audio file at the book's own path, when no other " +
	"book has a record of that file. Then, for primary + organized books whose active book_file rows point at files that no longer exist, " +
	"repoints them at the audio actually in the book's folder: N chapter rows collapsed into one file keep ONE " +
	"row (repointed) and mark the rest missing; rows with an exact size match each repoint 1:1. Anything " +
	"ambiguous (several candidates, none, a file another book references, anything under an iTunes root, an " +
	"iTunes-linked row whose new file has no mapped iTunes path) is reported and left alone. A repointed row " +
	"with an iTunes link gets itunes_path rewritten to the new file's mapped path (persistent ID kept) and the " +
	"book is enqueued for iTunes write-back. Never deletes a row. Fills Duration with a header read. DRY-RUN BY DEFAULT: {\"dryRun\":false} to write; " +
	"optional book_ids and limit."

// repointMissingToFolderAudioNative is the native kind. Preview is the dry run
// HEAD defaulted to; Live repoints. The result is the report HEAD persisted.
func (p *Plugin) repointMissingToFolderAudioNative(deps t6g7Deps, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	c := t6g7Common(rfKind, sched)
	c.Title = "Repoint missing book files to the audio in their folder"
	c.Help = rfHelp
	// The one write is a book's rows in a single UpdateBookFiles call; the per-row
	// report is a file written in Preview too.
	c.Effects = tasks.Writes(t6g7Res(resources.Union(t6WriterResources["UpdateBookFiles"],
		[]ops.Resource{ops.ResFiles})...)...).PerItem(t6g3Res(ops.ResBooks))
	// FromZero after a restart (HEAD was Drop): a book is written in one
	// UpdateBookFiles call and a repointed row is no longer missing, so a re-run
	// skips it; the per-op report file is simply overwritten.
	c.Resume = tasks.ResumeFromZero
	c.Priority = tasks.PriorityLow
	c.ConcurrencyKey = tasks.Key("books.maintenance.repoint-missing-to-folder-audio")
	// HEAD refuses a live repoint while a library scan is queued or running; a
	// running scan holds the native run.
	c.NotWhile = nativeScanNotWhile()
	return tasks.Task(rfKind, tasks.TaskSpec[json.RawMessage, rfReport]{
		Common: c,
		Run: func(rc *tasks.RC, raw json.RawMessage) (rfReport, error) {
			params, err := t6g7DecodeStrictNative[rfParams](rfKind, raw)
			if err != nil {
				return rfReport{}, err
			}
			if err := params.validate(); err != nil {
				return rfReport{}, err
			}
			for _, d := range []struct {
				name string
				set  bool
			}{{"Store", deps.Store != nil}, {"RootDir", deps.RootDir != nil}, {"ResolveReportPath", deps.ResolveReportPath != nil}} {
				if err := t6g7NeedDep(rfKind, d.name, d.set); err != nil {
					return rfReport{}, err
				}
			}
			// Fail closed like repoint-unrecorded-renames: with no resolvable iTunes
			// roots the op cannot prove a path is outside them.
			roots, err := itunesProtectedRoots()
			if err != nil {
				return rfReport{}, fmt.Errorf("%s: resolve iTunes roots: %w", rfOpName, err)
			}
			reportPath, err := deps.ResolveReportPath(params.ReportPath, rfOpName+"-"+string(rc.RunID())+".tsv")
			if err != nil {
				return rfReport{}, fmt.Errorf("%s: %w", rfOpName, err)
			}
			env := rfCoreEnv{
				t6g7Env: t6g7NativeEnv(rc),
				Reads:   deps.Store, Queue: deps.Store, RootDir: deps.RootDir(),
				ITunesRoots: roots, ITunesPathFor: rfProductionITunesPathFor(),
			}
			if env.Live {
				w, err := t6g7NewWriter(rfKind, deps, rc)
				if err != nil {
					return rfReport{}, err
				}
				env.Writer = w
				env.StandDown = t6g7NativeStandDown(rc, deps.StandDownKey)
			}
			report, runErr := repointMissingToFolderAudioCore(rc.Context(), params, env)
			rfConclude(env.t6g7Env, reportPath, report)
			return *report, runErr
		},
	})
}

// rfConclude is the tail both shells share once the core has run: the per-row
// TSV (only when a book was decided), the result document where the shell keeps
// one (HEAD persists it; a native Task returns it), and the summary line.
func rfConclude(env t6g7Env, reportPath string, report *rfReport) {
	if len(report.Books) > 0 {
		if wErr := writeRFReport(reportPath, report.Books); wErr != nil {
			env.Logger.Error(rfOpName+": FAILED to write the per-row report", "path", reportPath, "err", wErr)
		} else {
			report.ReportPath = reportPath
		}
	}
	if env.SetResult != nil {
		if sErr := env.SetResult(report); sErr != nil {
			env.Logger.Warn(rfOpName+": result not persisted", "err", sErr)
		}
	}
	env.Logger.Info(rfOpName+" complete", "summary", report.summary())
}

// rfProductionITunesPathFor is the library -> iTunes path mapping the op runs
// with: metafetch.ComputeITunesPath over the configured iTunes path mappings,
// the function organize, path-reconcile, path-repair and
// recompute-itunes-paths all write itunes_path with. "" = no mapping covers
// the path.
func rfProductionITunesPathFor() func(string) string { return metafetch.ComputeITunesPath }

// rfBook is one scoped book and its active rows.
type rfBook struct {
	core database.BookCore
	rows []database.BookFileCore // active (Missing=false) rows
	// missing[i] is true when rows[i]'s file is gone; unreadable when stat
	// failed for any other reason.
	missing    []bool
	unreadable bool
	// scoped is true for a book ABS lists that has active rows: the folder
	// decisions apply to it.
	scoped bool
	// only is the book's one row, whatever its Missing flag (nil when the book
	// has several). ownPath is set by the stat sweep when that row's file is
	// gone and the book's file_path is an audio file on disk.
	only    *database.BookFileCore
	ownPath os.FileInfo
}

// statOwnPath fills ownPath.
func (b *rfBook) statOwnPath() {
	target := strings.TrimSpace(b.core.FilePath)
	if b.only == nil || target == "" || !linkintegrity.IsAudioFile(target) || filepath.Clean(b.only.FilePath) == filepath.Clean(target) {
		return
	}
	if _, err := os.Stat(b.only.FilePath); !os.IsNotExist(err) {
		return
	}
	if st, err := os.Stat(target); err == nil && st.Mode().IsRegular() {
		b.ownPath = st
	}
}

func (b *rfBook) missingCount() int {
	n := 0
	for _, m := range b.missing {
		if m {
			n++
		}
	}
	return n
}

// rfNewReport is an empty report in the given mode.
func rfNewReport(dryRun bool) *rfReport {
	return &rfReport{DryRun: dryRun, ByDecision: map[string]int{}, ByReason: map[string]int{}, ByOutcome: map[string]int{}}
}

// repointMissingToFolderAudioCore plans, and on a live run applies, the repoints.
// It is the body both shells share.
func repointMissingToFolderAudioCore(ctx context.Context, params rfParams, env rfCoreEnv) (*rfReport, error) {
	log := env.Logger
	dryRun := !env.Live
	report := rfNewReport(dryRun)
	if env.Reads == nil {
		return report, fmt.Errorf("%s: database not initialized", rfOpName)
	}
	if err := params.validate(); err != nil {
		return report, err
	}
	if strings.TrimSpace(env.RootDir) == "" {
		return report, fmt.Errorf("%s: root_dir is not set; cannot tell which folders are in the library", rfOpName)
	}
	if env.Live && env.Writer == nil {
		return report, fmt.Errorf("%s: no writer for a live run", rfOpName)
	}
	plan := env.planEnv()

	// --- scope: primary + organized books, and their active rows ---
	requested := params.bookIDs()
	books, err := rfScopedBooks(env.Reads, requested)
	if err != nil {
		return report, err
	}
	liveBooks := books.live
	// The default list: retired rows are never repaired. Their claim on a path is
	// honoured separately, by rfPathClaim, which counts a retired row as a claim
	// on its file (two rows on one file is what a repoint onto it would make).
	files, err := env.Reads.GetAllBookFilesCore()
	if err != nil {
		return report, fmt.Errorf("%s: load book files: %w", rfOpName, err)
	}
	byBook := map[string]*rfBook{}
	for _, c := range books.scoped {
		byBook[c.ID] = &rfBook{core: c, scoped: true}
	}
	for _, c := range books.others {
		byBook[c.ID] = &rfBook{core: c}
	}
	rowCount := map[string]int{}
	for i := range files {
		b := byBook[files[i].BookID]
		if b == nil {
			continue
		}
		rowCount[files[i].BookID]++
		b.only = nil
		if rowCount[files[i].BookID] == 1 && strings.TrimSpace(files[i].FilePath) != "" {
			b.only = &files[i]
		}
		if b.scoped && !files[i].Missing && strings.TrimSpace(files[i].FilePath) != "" {
			b.rows = append(b.rows, files[i])
		}
	}
	scoped := make([]*rfBook, 0, len(byBook))
	for _, b := range byBook {
		b.scoped = len(b.rows) > 0
		if b.scoped || b.only != nil {
			scoped = append(scoped, b)
		}
		if b.scoped {
			report.ScopedBooks++
		}
	}
	sort.Slice(scoped, func(i, j int) bool { return scoped[i].core.ID < scoped[j].core.ID })
	log.Info(rfOpName+" start", "dry_run", dryRun, "scoped_books", report.ScopedBooks, "stat_books", len(scoped), "limit", params.Limit)

	// --- phase 1: stat every active row (parallel, I/O bound) ---
	var statDone atomic.Int64
	err = env.Items(ctx, rfStatParallelism(), len(scoped), t6g7ItemsOptions{
		Collect: true,
		Label: func(_, t int) string {
			return fmt.Sprintf("Stat: %d/%d books", statDone.Load(), t)
		},
	}, func(_ context.Context, i int) error {
		b := scoped[i]
		defer statDone.Add(1)
		b.statOwnPath()
		b.missing = make([]bool, len(b.rows))
		for i := range b.rows {
			_, serr := os.Stat(b.rows[i].FilePath)
			switch {
			case serr == nil:
			case os.IsNotExist(serr):
				b.missing[i] = true
			default:
				b.unreadable = true
			}
		}
		return nil
	})
	if err != nil {
		return report, fmt.Errorf("%s: stat sweep: %w", rfOpName, err)
	}
	var affected []*rfBook // ABS-listed books with a dead active row, and own-path books
	for _, b := range scoped {
		if b.ownPath != nil {
			report.OwnPathBooks++
		}
		if b.missingCount() > 0 || b.ownPath != nil {
			affected = append(affected, b)
		}
	}
	inScope := map[string]bool{}
	for _, c := range books.scoped {
		inScope[c.ID] = true
	}
	for _, b := range affected {
		inScope[b.core.ID] = true
	}
	for _, id := range requested {
		if !inScope[id] {
			report.OutOfScope = append(report.OutOfScope, id)
		}
	}
	report.BooksWithMissing = len(affected)
	if params.Limit > 0 && len(affected) > params.Limit {
		report.CappedAt = params.Limit
		affected = affected[:params.Limit]
	}
	report.Planned = len(affected)
	if len(affected) > 0 {
		built, berr := env.Reads.BookAtPathIndexBuilt()
		if berr != nil || !built {
			report.Aborted = fmt.Sprintf("book_atpath index not built (built=%v err=%v); every per-file owner check "+
				"would scan every book row. Run maintenance.book-atpath-index-backfill first", built, berr)
			return report, fmt.Errorf("%s: %s", rfOpName, report.Aborted)
		}
	}

	// --- phase 2: plan each book (parallel, read-only) ---
	results := make([]rfBookResult, len(affected))
	idx := map[*rfBook]int{}
	for i, b := range affected {
		idx[b] = i
	}
	var planDone atomic.Int64
	var ownerCheckDown atomic.Bool
	err = env.Items(ctx, rfPlanParallelism(), len(affected), t6g7ItemsOptions{
		Collect: true,
		Label: func(_, t int) string {
			return fmt.Sprintf("Plan: %d/%d books", planDone.Load(), t)
		},
	}, func(_ context.Context, i int) error {
		b := affected[i]
		defer planDone.Add(1)
		r := planRFBook(plan, liveBooks, b)
		if r.Reason == "owner-check-unavailable" {
			ownerCheckDown.Store(true)
		}
		results[idx[b]] = r
		return nil
	})
	if err != nil {
		return report, fmt.Errorf("%s: plan: %w", rfOpName, err)
	}

	// Serial collision pass: a target planned by two books is ambiguous for
	// both, whichever worker happened to plan first.
	targetBooks := map[string][]int{}
	for i := range results {
		if results[i].plan == nil {
			continue
		}
		for _, target := range results[i].NewPaths {
			targetBooks[target] = append(targetBooks[target], i)
		}
	}
	for target, owners := range targetBooks {
		if len(owners) < 2 {
			continue
		}
		for _, i := range owners {
			if results[i].plan == nil {
				continue
			}
			results[i] = rfAmbiguous(results[i], "target-collision",
				fmt.Sprintf("%d books plan %s", len(owners), target))
		}
	}

	if ownerCheckDown.Load() {
		// memdb is not complete (e.g. the ~130 s warmup after a restart), so
		// "no row references this file" cannot be proved for ANY book. Refuse
		// the whole apply rather than write the books that happened to be
		// planned before or after the gap.
		report.Aborted = "BookFilesAtPath unavailable (memdb not serving or incomplete); re-run after warmup"
	}

	if dryRun || report.Aborted != "" {
		finishRFReport(report, results)
		if report.Aborted != "" {
			return report, fmt.Errorf("%s: %s", rfOpName, report.Aborted)
		}
		return report, nil
	}

	// --- phase 3: write (parallel, one book per item) ---
	if err := refuseWhileLibraryScanActive(env.Queue, rfOpName); err != nil {
		finishRFReport(report, results)
		return report, err
	}
	if env.StandDown == nil {
		finishRFReport(report, results)
		return report, fmt.Errorf("%s: acquire scan stand-down: no interlock configured; nothing written", rfOpName)
	}
	hold, sdErr := env.StandDown(ctx, rfOpName+" apply")
	if sdErr != nil {
		finishRFReport(report, results)
		return report, fmt.Errorf("%s: acquire scan stand-down: %w", rfOpName, sdErr)
	}
	defer hold.Release()

	var work []int
	for i := range results {
		if results[i].plan != nil {
			results[i].Outcome = rfOutcomeSkipped
			work = append(work, i)
		}
	}
	// Each index i is written by exactly one worker and read only after
	// RunItems returns, so results needs no lock.
	var lost atomic.Bool
	var writeDone atomic.Int64
	err = env.Items(ctx, rfWriteParallelism(), len(work), t6g7ItemsOptions{
		Collect: true,
		Label: func(_, t int) string {
			return fmt.Sprintf("Write: %d/%d books", writeDone.Load(), t)
		},
	}, func(itemCtx context.Context, w int) error {
		i := work[w]
		defer writeDone.Add(1)
		if lost.Load() {
			return nil
		}
		if hold.Lost() {
			lost.Store(true)
			log.Warn(rfOpName + ": scan stand-down lease lost; aborting remaining writes")
			return nil
		}
		r := results[i]
		release, lockErr := booklock.Hold(itemCtx, r.BookID)
		if lockErr != nil {
			return lockErr
		}
		defer release()
		outcome, errText := applyRFBook(itemCtx, env, liveBooks, r, func() bool {
			if lost.Load() {
				return true
			}
			if hold.Lost() {
				lost.Store(true)
				return true
			}
			return false
		})
		results[i].Outcome = outcome
		results[i].Error = errText
		return nil
	})
	finishRFReport(report, results)
	if err != nil {
		return report, fmt.Errorf("%s: write: %w", rfOpName, err)
	}
	if lost.Load() {
		report.Aborted = "scan stand-down lease lapsed mid-apply; books marked not_attempted were not written"
		return report, fmt.Errorf("%s: %s", rfOpName, report.Aborted)
	}
	return report, nil
}

// rfScope is the primary + organized books and every book's liveness.
type rfScope struct {
	scoped []database.BookCore
	// others are the live books ABS does not list; only the own-path decision
	// applies to them.
	others []database.BookCore
	// live maps EVERY book ID to whether it is live (not marked for deletion),
	// so a candidate's owner check is a map read, not a store read.
	live map[string]bool
}

func rfScopedBooks(store rfReads, only []string) (rfScope, error) {
	want := map[string]bool{}
	for _, id := range only {
		want[id] = true
	}
	s := rfScope{live: map[string]bool{}}
	// The scope is exactly what ABS lists: the shared filter, not a hand-
	// written copy of it. The copy this replaced required an EXPLICIT primary
	// flag and ignored quarantine, so it skipped organized books with a nil
	// flag (which ABS lists) and repaired quarantined ones (which ABS hides).
	absLists := database.ABSLibraryFilter()
	for offset := 0; ; offset += bookPageSize {
		page, err := store.GetAllBooksCore(bookPageSize, offset)
		if err != nil {
			return s, fmt.Errorf("%s: load books: %w", rfOpName, err)
		}
		for i := range page {
			b := page[i]
			live := !b.IsSoftDeleted()
			s.live[b.ID] = live
			if !live || (len(want) > 0 && !want[b.ID]) {
				continue
			}
			if !absLists.MatchesCore(&b) {
				s.others = append(s.others, b)
				continue
			}
			s.scoped = append(s.scoped, b)
		}
		if len(page) < bookPageSize {
			break
		}
	}
	return s, nil
}

func rfAmbiguous(r rfBookResult, reason, detail string) rfBookResult {
	r.Decision = rfDecisionAmbiguous
	r.Reason = reason
	if detail != "" {
		r.Detail = detail
	}
	r.plan = nil
	r.NewPaths = nil
	r.Changes = nil
	r.ChangeCount = 0
	r.DurationSec = 0
	r.DurationSource = ""
	return r
}

// planRFBook decides one book: the own-path decision first, then, for a book
// ABS lists that it refused, the folder decisions. Read-only apart from the
// header probe.
func planRFBook(env rfPlanEnv, liveBooks map[string]bool, b *rfBook) rfBookResult {
	if b.ownPath != nil {
		r := planRFOwnPath(env, liveBooks, b)
		if r.plan != nil || !b.scoped || b.missingCount() == 0 || r.Reason == "owner-check-unavailable" {
			return r
		}
	}
	return planRFFolder(env, liveBooks, b)
}

// planRFOwnPath points the book's one dead row at the book's own file.
func planRFOwnPath(env rfPlanEnv, liveBooks map[string]bool, b *rfBook) rfBookResult {
	row, target := *b.only, filepath.Clean(b.core.FilePath)
	r := rfBookResult{BookID: b.core.ID, Title: b.core.Title, ActiveRows: len(b.rows), MissingRows: 1,
		Folder: filepath.Dir(target), Candidates: []string{target}, CandidateCount: 1}
	for _, p := range []string{row.FilePath, target} {
		if underITunes(p, env.itunesRoots) {
			return rfAmbiguous(r, "itunes-path", p)
		}
	}
	claim, err := rfAnyClaim(env.store, liveBooks, b.core.ID, target)
	switch {
	case errors.Is(err, database.ErrBookFilesAtPathUnavailable):
		return rfAmbiguous(r, "owner-check-unavailable", err.Error())
	case err != nil:
		return rfAmbiguous(r, "owner-check-failed", err.Error())
	case claim != "":
		return rfAmbiguous(r, "own-path-held-by-other-book", target+" is "+claim)
	}
	size := b.ownPath.Size()
	if row.FileSize > 0 {
		r.SizeRatio = float64(size) / float64(row.FileSize)
		if math.Abs(r.SizeRatio-1) > rfOwnPathSizeTolerance {
			return rfAmbiguous(r, "own-path-size-differs", fmt.Sprintf("file %d bytes vs row %d bytes", size, row.FileSize))
		}
	}
	plan := rfNewPlan()
	plan.OwnPath = true
	plan.ResetContent = row.FileSize != size
	plan.Repoints[row.ID] = target
	plan.noteRow(row)
	r.Decision = rfDecisionOwnPath
	r.Reason = "1 row -> the book's own file"
	r.NewPaths = []string{target}
	r.Changes = []rfChange{{FileID: row.ID, Action: rfActionRepoint, OldPath: row.FilePath, NewPath: target}}
	return finishRFPlan(env, r, plan)
}

// rfAnyClaim describes what holds path against bookID, or "". Unlike
// rfPathClaim it counts a row of a trashed or vanished book too: restoring that
// book would put two rows on one file, so which of them owns it is a decision
// for a person.
func rfAnyClaim(store rfReads, liveBooks map[string]bool, bookID, path string) (string, error) {
	claim, err := rfPathClaim(store, liveBooks, bookID, path)
	if err != nil {
		return "", err
	}
	if claim.held() {
		return claim.describe(), nil
	}
	rows, err := store.BookFilesAtPath(path)
	if err != nil {
		return "", err
	}
	for i := range rows {
		return "recorded by book " + rows[i].BookID + ", which is not a live book", nil
	}
	return "", nil
}

func rfNewPlan() *rfPlan {
	return &rfPlan{Repoints: map[string]string{}, OldPaths: map[string]string{}, WasMissing: map[string]bool{},
		Probes: map[string]rfProbe{}, ITunesNew: map[string]string{}, ITunesOld: map[string]rfITunesLink{}}
}

// noteRow records f as the plan saw it, for the apply's re-check.
func (p *rfPlan) noteRow(f database.BookFileCore) {
	p.OldPaths[f.ID] = f.FilePath
	p.WasMissing[f.ID] = f.Missing
	p.ITunesOld[f.ID] = rfITunesLink{Path: f.ITunesPath, PID: f.ITunesPersistentID}
}

// planRFFolder decides one ABS-listed book by what is in its folder.
func planRFFolder(env rfPlanEnv, liveBooks map[string]bool, b *rfBook) rfBookResult {
	r := rfBookResult{BookID: b.core.ID, Title: b.core.Title, ActiveRows: len(b.rows), MissingRows: b.missingCount()}
	amb := func(reason, detail string) rfBookResult { return rfAmbiguous(r, reason, detail) }

	if b.unreadable {
		return amb("unreadable", "stat failed for a reason other than not-exist")
	}
	for i := range b.rows {
		f := &b.rows[i]
		if underITunes(f.FilePath, env.itunesRoots) {
			return amb("itunes-path", f.FilePath)
		}
	}

	folder, reason := rfFolder(env, b)
	if reason != "" {
		return amb(reason, folder)
	}
	r.Folder = folder

	// A book whose own file_path IS this folder (a directory book, or a
	// rowless one) owns what is in it, and neither index lookup on a FILE
	// below can see it: it has no rows, and its path is the folder.
	folderOwner, err := rfOtherLiveBook(env.store, b.core.ID, folder)
	if err != nil {
		return amb("owner-check-failed", err.Error())
	}
	if folderOwner != "" {
		return amb("folder-shared-with-other-book", "the folder is book "+folderOwner+"'s file_path")
	}

	entries, err := os.ReadDir(folder)
	if err != nil {
		return amb("folder-unreadable", err.Error())
	}
	own := map[string]bool{}
	for i := range b.rows {
		own[filepath.Clean(b.rows[i].FilePath)] = true
	}
	type cand struct {
		path string
		size int64
	}
	var cands []cand
	for _, e := range entries {
		if !e.Type().IsRegular() || !linkintegrity.IsAudioFile(e.Name()) {
			continue
		}
		path := filepath.Join(folder, e.Name())
		if own[path] {
			continue // this book already points at it
		}
		claim, oerr := rfPathClaim(env.store, liveBooks, b.core.ID, path)
		if oerr != nil {
			if errors.Is(oerr, database.ErrBookFilesAtPathUnavailable) {
				return amb("owner-check-unavailable", oerr.Error())
			}
			return amb("owner-check-failed", oerr.Error())
		}
		if claim.held() {
			// Any other book's audio in the folder makes a lone unowned file
			// a stray, not this book's consolidation. A retired version's file
			// is not this book's to take either, the book's own included.
			return amb("folder-shared-with-other-book", path+" is "+claim.describe())
		}
		info, serr := e.Info()
		if serr != nil {
			return amb("folder-unreadable", serr.Error())
		}
		cands = append(cands, cand{path: path, size: info.Size()})
	}
	for _, c := range cands {
		r.Candidates = append(r.Candidates, c.path)
	}
	r.CandidateCount = len(cands)
	if len(cands) == 0 {
		return amb("no-candidate", "")
	}

	allMissing := r.MissingRows == r.ActiveRows
	plan := rfNewPlan()

	switch {
	case allMissing && len(cands) == 1:
		target := cands[0]
		var total int64
		for i := range b.rows {
			total += b.rows[i].FileSize
		}
		if total <= 0 {
			return amb("size-unverifiable", "no row recorded a file size")
		}
		r.SizeRatio = float64(target.size) / float64(total)
		if r.SizeRatio < rfSizeRatioMin || r.SizeRatio > rfSizeRatioMax {
			return amb("size-implausible", fmt.Sprintf("candidate %d bytes vs rows %d bytes", target.size, total))
		}
		rows := append([]database.BookFileCore(nil), b.rows...)
		sort.Slice(rows, func(i, j int) bool {
			if rows[i].DiscNumber != rows[j].DiscNumber {
				return rows[i].DiscNumber < rows[j].DiscNumber
			}
			if rows[i].TrackNumber != rows[j].TrackNumber {
				return rows[i].TrackNumber < rows[j].TrackNumber
			}
			return rows[i].FilePath < rows[j].FilePath
		})
		keep := rows[0]
		for _, f := range rows[1:] {
			// Scratch BookFile (own Duration pointer) to ask BookFileRuntimeSec.
			bf := f.AsBookFile()
			if database.BookFileRuntimeSec(&bf) > 0 {
				return amb("superseded-rows-carry-duration",
					"row "+f.ID+" would be marked missing but carries a duration ABS would still sum")
			}
		}
		r.Decision = rfDecisionConsolidated
		r.Reason = fmt.Sprintf("%d row(s) -> 1 file", len(rows))
		plan.Repoints[keep.ID] = target.path
		plan.noteRow(keep)
		// Reset whenever rows collapse: the kept row described ONE chapter,
		// so even an equal size is a coincidence, and a chapter duration left
		// in place would survive EnsureDuration (it never overwrites > 0).
		plan.ResetContent = len(rows) > 1 || keep.FileSize != target.size
		r.Changes = append(r.Changes, rfChange{FileID: keep.ID, Action: rfActionRepoint, OldPath: keep.FilePath, NewPath: target.path})
		for _, f := range rows[1:] {
			plan.MarkMissing = append(plan.MarkMissing, f.ID)
			plan.noteRow(f)
			r.Changes = append(r.Changes, rfChange{FileID: f.ID, Action: rfActionMarkMissing, OldPath: f.FilePath})
		}
		r.NewPaths = []string{target.path}
	default:
		bySize := map[int64][]string{}
		for _, c := range cands {
			bySize[c.size] = append(bySize[c.size], c.path)
		}
		used := map[string]string{}
		for i := range b.rows {
			if !b.missing[i] {
				continue
			}
			f := b.rows[i]
			if f.FileSize <= 0 {
				return amb("size-unverifiable", "missing row "+f.ID+" has no recorded size")
			}
			match := bySize[f.FileSize]
			switch {
			case len(match) == 0:
				if allMissing {
					return amb("multiple-candidates", fmt.Sprintf("%d unowned audio files and no exact size match for row %s", len(cands), f.ID))
				}
				return amb("no-size-match", "missing row "+f.ID)
			case len(match) > 1:
				return amb("multiple-size-matches", fmt.Sprintf("%d files of %d bytes", len(match), f.FileSize))
			}
			if prev, dup := used[match[0]]; dup {
				return amb("size-match-shared", "rows "+prev+" and "+f.ID+" match the same file")
			}
			used[match[0]] = f.ID
			plan.Repoints[f.ID] = match[0]
			plan.noteRow(f)
			r.Changes = append(r.Changes, rfChange{FileID: f.ID, Action: rfActionRepoint, OldPath: f.FilePath, NewPath: match[0]})
			r.NewPaths = append(r.NewPaths, match[0])
		}
		r.Decision = rfDecisionSizeMatch
		r.Reason = fmt.Sprintf("%d row(s) matched 1:1 by size", len(plan.Repoints))
	}
	return finishRFPlan(env, r, plan)
}

// finishRFPlan is the tail every decision shares: the iTunes rules, the header
// read of each target, and the plan put on the result.
func finishRFPlan(env rfPlanEnv, r rfBookResult, plan *rfPlan) rfBookResult {
	amb := func(reason, detail string) rfBookResult { return rfAmbiguous(r, reason, detail) }
	for _, target := range r.NewPaths {
		if underITunes(target, env.itunesRoots) {
			return amb("itunes-path", target)
		}
	}
	// An iTunes-linked row that is repointed gets its new file's mapped
	// iTunes path. No mapping, no write: the book is ambiguous.
	for id, target := range plan.Repoints {
		if !plan.ITunesOld[id].linked() {
			continue
		}
		want := ""
		if env.itunesPathFor != nil {
			want = env.itunesPathFor(target)
		}
		if want == "" {
			return amb("itunes-path-unmappable", "row "+id+" carries an iTunes link and no iTunes path mapping covers "+target)
		}
		plan.ITunesNew[id] = want
	}
	for i := range r.Changes {
		if want, ok := plan.ITunesNew[r.Changes[i].FileID]; ok {
			r.Changes[i].OldITunesPath = plan.ITunesOld[r.Changes[i].FileID].Path
			r.Changes[i].NewITunesPath = want
		}
	}

	// Header-read each target once, here, so the dry run reports the duration
	// the apply will write. The scratch row carries only the path: Known{} (no
	// book duration) because a class-A book's Duration is nil or small and
	// would otherwise be written as real.
	sources := map[string]bool{}
	for _, target := range r.NewPaths {
		probe := rfProbe{Size: -1}
		if st, serr := os.Stat(target); serr == nil { // before the read, so a change during it is caught at apply
			probe.Size, probe.ModTime = st.Size(), st.ModTime()
		}
		scratch := database.BookFile{FilePath: target}
		src := bookfileaudio.EnsureDuration(&scratch, bookfileaudio.Known{}, env.planProbeLog())
		sources[src.String()] = true
		scratchSec, _ := scratch.DurationSec() // unknown is 0, as before
		probe.Info = mediainfo.MediaInfo{Duration: scratchSec, Codec: scratch.Codec}
		probe.Source = src
		// The failure text the plan-time probe recorded, replayed at apply:
		// a bare MediaInfo{Duration, Codec} would turn a missing ffprobe
		// into a counted "0s" attempt.
		probe.Failure = scratch.Scan.DurationOK.LastError
		plan.Probes[target] = probe
		r.DurationSec += scratchSec
	}
	var srcs []string
	for s := range sources {
		srcs = append(srcs, s)
	}
	sort.Strings(srcs)
	r.DurationSource = strings.Join(srcs, ",")

	// The full change list stays on the result until finishRFReport trims
	// the serialized copy; the TSV is written from the plan.
	r.ChangeCount = len(r.Changes)
	r.plan = plan
	return r
}

// rfFolder picks the book's folder: the one existing directory of its missing
// rows, else book.file_path's directory. The folder must be inside the library
// root and outside every iTunes root.
func rfFolder(env rfPlanEnv, b *rfBook) (string, string) {
	dirs := map[string]bool{}
	for i := range b.rows {
		if !b.missing[i] {
			continue
		}
		d := filepath.Dir(filepath.Clean(b.rows[i].FilePath))
		if st, err := os.Stat(d); err == nil && st.IsDir() {
			dirs[d] = true
		}
	}
	if len(dirs) > 1 {
		var list []string
		for d := range dirs {
			list = append(list, d)
		}
		sort.Strings(list)
		return strings.Join(list, " | "), "multiple-folders"
	}
	folder := ""
	for d := range dirs {
		folder = d
	}
	if folder == "" {
		bp := strings.TrimSpace(b.core.FilePath)
		if bp == "" {
			return "", "folder-gone"
		}
		bp = filepath.Clean(bp)
		st, err := os.Stat(bp)
		switch {
		case err == nil && st.IsDir():
			folder = bp
		case err == nil:
			folder = filepath.Dir(bp)
		default:
			return bp, "folder-gone"
		}
	}
	if !pathutil.IsWithin(folder, filepath.Clean(env.rootDir)) || filepath.Clean(folder) == filepath.Clean(env.rootDir) {
		return folder, "folder-outside-library"
	}
	if underITunes(folder, env.itunesRoots) {
		return folder, "itunes-path"
	}
	return folder, ""
}

// rfClaim is what stops a repoint of bookID's row onto a path: a live book
// other than bookID that references it, or a retired version that holds it.
type rfClaim struct {
	// OtherBookID is a live book other than bookID that references the path
	// through a book_file row or its own file_path ("" when none does).
	OtherBookID string
	// RetiredHolderBookID is the book a retired version holding the path is keyed
	// under ("" when none does). It can be bookID itself.
	RetiredHolderBookID string
}

func (c rfClaim) held() bool { return c.OtherBookID != "" || c.RetiredHolderBookID != "" }

// describe is the claim as a clause for a refusal message.
func (c rfClaim) describe() string {
	if c.OtherBookID != "" {
		return "referenced by book " + c.OtherBookID
	}
	return "held by a retired version of book " + c.RetiredHolderBookID
}

// rfPathClaim says whether path is claimed against a repoint of bookID's row:
// by a live book other than bookID that references it through a book_file row
// or its own file_path, or by a retired version.
//
// A retired row is a claim whoever it is keyed under (database.RetiredClaimOnPath):
// repointing a live row onto its file puts two rows on one file, whether or not
// the holder is a live book and even when the holder is bookID itself, so the
// liveBooks and bookID filters below apply to live rows only. A live holder is
// not reported as an OTHER owner on the strength of a retired row, though: a
// live owner is named only for what it actively references.
func rfPathClaim(store rfReads, liveBooks map[string]bool, bookID, path string) (rfClaim, error) {
	rows, err := store.BookFilesAtPath(path)
	if err != nil {
		return rfClaim{}, err
	}
	if held := database.RetiredClaimOnPath(rows); held != nil {
		return rfClaim{RetiredHolderBookID: held.BookID}, nil
	}
	for i := range rows {
		if rows[i].BookID != bookID && liveBooks[rows[i].BookID] {
			return rfClaim{OtherBookID: rows[i].BookID}, nil
		}
	}
	other, err := rfOtherLiveBook(store, bookID, path)
	return rfClaim{OtherBookID: other}, err
}

// rfOtherLiveBook returns a live book other than bookID whose file_path is
// exactly path, or "".
func rfOtherLiveBook(store rfReads, bookID, path string) (string, error) {
	ids, err := store.LiveBookIDsAtPath(path)
	if err != nil {
		return "", fmt.Errorf("live books at %s: %w", path, err)
	}
	for _, id := range ids {
		if id != bookID {
			return id, nil
		}
	}
	return "", nil
}

// applyRFBook writes one planned book. It re-reads the rows and re-checks
// every precondition first; a book that changed since the plan is skipped.
func applyRFBook(ctx context.Context, env rfCoreEnv, liveBooks map[string]bool, r rfBookResult, abort func() bool) (string, string) {
	plan := r.plan
	for _, target := range r.NewPaths {
		st, err := os.Stat(target)
		if err != nil || !st.Mode().IsRegular() {
			return rfOutcomeChanged, "target no longer a regular file: " + target
		}
		if probe, ok := plan.Probes[target]; ok && !probe.matches(st) {
			return rfOutcomeChanged, "target changed since the plan's header read: " + target
		}
		claim, err := rfPathClaim(env.Reads, liveBooks, r.BookID, target)
		if err != nil {
			return rfOutcomeFailed, "owner re-check: " + err.Error()
		}
		if claim.held() {
			return rfOutcomeChanged, target + " is now " + claim.describe()
		}
		if plan.OwnPath {
			held, err := rfAnyClaim(env.Reads, liveBooks, r.BookID, target)
			if err != nil {
				return rfOutcomeFailed, "owner re-check: " + err.Error()
			}
			if held != "" {
				return rfOutcomeChanged, target + " is now " + held
			}
		}
	}
	rows, err := env.Reads.GetBookFiles(r.BookID)
	if err != nil {
		return rfOutcomeFailed, "load rows: " + err.Error()
	}
	byID := make(map[string]*database.BookFile, len(rows))
	for i := range rows {
		byID[rows[i].ID] = &rows[i]
	}
	if plan.OwnPath {
		// Another job may have moved the book or given it rows since.
		if len(rows) != 1 {
			return rfOutcomeChanged, fmt.Sprintf("the book has %d rows now, not 1", len(rows))
		}
		cur, err := env.Reads.GetBookByID(r.BookID)
		if err != nil {
			return rfOutcomeFailed, "load book: " + err.Error()
		}
		if cur == nil || cur.IsSoftDeleted() || filepath.Clean(cur.FilePath) != r.NewPaths[0] {
			return rfOutcomeChanged, "the book was moved or removed since the plan"
		}
	}
	var out []*database.BookFile
	for id, old := range plan.OldPaths {
		f := byID[id]
		if f == nil || f.Missing != plan.WasMissing[id] || f.FilePath != old {
			return rfOutcomeChanged, "row " + id + " changed since the plan"
		}
		if (rfITunesLink{Path: f.ITunesPath, PID: f.ITunesPersistentID}) != plan.ITunesOld[id] {
			return rfOutcomeChanged, "row " + id + "'s iTunes link changed since the plan"
		}
		if _, serr := os.Stat(old); !os.IsNotExist(serr) {
			return rfOutcomeChanged, "row " + id + "'s old path is present again"
		}
	}
	// Deterministic write order: repointed rows first (by ID), then the rows
	// marked missing, so an abort mid-book never leaves a book with every row
	// missing and none repointed.
	var repointIDs []string
	for id := range plan.Repoints {
		repointIDs = append(repointIDs, id)
	}
	sort.Strings(repointIDs)
	for _, id := range repointIDs {
		f := byID[id]
		target := plan.Repoints[id]
		f.FilePath = target
		if plan.ResetContent {
			st, serr := os.Stat(target)
			if serr != nil {
				return rfOutcomeChanged, "target vanished: " + target
			}
			name, hash, kind := f.OriginalFilename, f.OriginalFileHash, f.OriginalFileHashKind
			rfResetContent(f, target, st.Size())
			if plan.OwnPath {
				f.OriginalFilename, f.OriginalFileHash, f.OriginalFileHashKind = name, hash, kind
			}
		}
		if plan.OwnPath {
			f.Missing = false
		}
		rfApplyProbe(f, plan.Probes[target])
		if want, ok := plan.ITunesNew[id]; ok {
			// The persistent ID is untouched: the same iTunes track now
			// points at the new file.
			f.ITunesPath = want
		}
		out = append(out, f)
	}
	for _, id := range plan.MarkMissing {
		f := byID[id]
		f.Missing = true
		out = append(out, f)
	}
	// The batch's per-row liveness stamp goes to the shell's own sink: HEAD's
	// reporter, or the native run's progress tick.
	res := writeBookFileBatchVia(ctx, env.Writer, out, bookFileBatchSink{Touch: env.Touch, Progress: env.Progress}, bookFileBatchHooks{Abort: abort})
	switch {
	case res.RowErrs > 0:
		return rfOutcomeFailed, fmt.Sprintf("%d of %d row writes failed", res.RowErrs, len(out))
	case res.Cancelled:
		return rfOutcomeFailed, fmt.Sprintf("stopped after %d of %d rows (cancelled or stand-down lost)", res.Applied, len(out))
	case res.RecomputeErrs > 0:
		return rfOutcomeApplied, "rows written; book aggregate recompute failed"
	}
	return rfOutcomeApplied, ""
}

// rfProbe is the header read of one repoint target, taken once at plan time so
// the dry run reports the duration the apply will write.
type rfProbe struct {
	// Info is the codec and the real duration (0 when none was found).
	Info mediainfo.MediaInfo
	// Source is what bookfileaudio.EnsureDuration decided for the target.
	Source bookfileaudio.Source
	// Failure is the DurationOK.LastError to record when Source is
	// SourceProbeFailed.
	Failure string
	// Size and ModTime are the target's stat taken just before the read. The
	// apply replays this outcome without reading the file again, so it first
	// checks the file is still the one that was read: a target replaced between
	// the plan and the write (a re-rip dropped in, a copy still in progress)
	// gets neither the old duration nor the old failure. Size is -1 when the stat
	// failed, which no later stat matches.
	Size    int64
	ModTime time.Time
}

// matches reports whether st is the file this probe read.
func (p rfProbe) matches(st os.FileInfo) bool {
	return st.Size() == p.Size && st.ModTime().Equal(p.ModTime)
}

// rfApplyProbe puts a plan-time probe's outcome on f. A real duration goes
// through EnsureDuration as before. Otherwise the codec is filled and the
// outcome the plan classified is replayed: a failed read of the file counts as
// an attempt, while one that could not run (no ffprobe, file absent) leaves the
// row unprobed. The file is not probed again.
func rfApplyProbe(f *database.BookFile, probe rfProbe) {
	if probe.Info.Duration > 0 {
		bookfileaudio.EnsureDuration(f, bookfileaudio.Known{Info: &probe.Info}, nil)
		return
	}
	if f.Codec == "" && probe.Info.Codec != "" {
		f.Codec = probe.Info.Codec
	}
	if probe.Source == bookfileaudio.SourceProbeFailed {
		f.RecordDurationProbeFailure(probe.Failure)
	}
}

// rfResetContent clears every field of f that describes the bytes it USED to
// point at, for a row repointed onto a different file (a consolidation). Left
// in place, the old chapter's hash would make content matching treat the row
// as that chapter, its duration would be kept by EnsureDuration (which never
// overwrites a positive value), and its fingerprint would describe audio the
// file does not start with. Every cleared field is recomputable from the file
// (the scanner re-hashes a row whose scan stamps are empty; the fingerprint
// and duration backfills refill theirs). Transcription and descriptive fields
// (title, track number, tags) are kept: they are not recomputable here, and
// the kept row is the first chapter, whose intro is the file's intro.
func rfResetContent(f *database.BookFile, target string, size int64) {
	f.FileSize = size
	f.Format = strings.TrimPrefix(strings.ToLower(filepath.Ext(target)), ".")
	f.OriginalFilename = filepath.Base(target)
	f.ResetDuration()
	f.Codec = ""
	f.BitrateKbps, f.SampleRateHz, f.Channels, f.BitDepth = 0, 0, 0, 0
	f.FileHash, f.OriginalFileHash, f.OriginalFileHashKind, f.PostMetadataHash = "", "", "", ""
	f.LastScanMtime, f.LastScanSize, f.NeedsRescan = nil, nil, nil
	f.AcoustIDFingerprint = nil
	f.AcoustIDFingerprintDurationSec = 0
	f.AcoustIDFPVersion = 0
	f.AcoustIDSeg0, f.AcoustIDSeg1, f.AcoustIDSeg2, f.AcoustIDSeg3 = "", "", "", ""
	f.AcoustIDSeg4, f.AcoustIDSeg5, f.AcoustIDSeg6 = "", "", ""
	f.AcoustIDOnlineRecordingID, f.AcoustIDOnlineScore, f.AcoustIDOnlineLookedUpAt = "", 0, nil
	f.FingerprintFailedAt, f.FingerprintFailureReason = nil, nil
	f.FingerprintFailureDetail, f.FingerprintDiagnosticJSON = nil, nil
	f.UpdatedAt = time.Now()
}

// finishRFReport fills the counts and the serialized book list.
func finishRFReport(report *rfReport, results []rfBookResult) {
	report.Books = make([]rfBookResult, 0, len(results))
	for _, r := range results {
		report.ByDecision[r.Decision]++
		key := r.Reason
		if r.Decision != rfDecisionAmbiguous {
			key = r.Decision
		}
		report.ByReason[key]++
		if r.Outcome != "" {
			report.ByOutcome[r.Outcome]++
		}
		if r.plan != nil && (report.DryRun || r.Outcome == rfOutcomeApplied) {
			report.RowsRepointed += len(r.plan.Repoints)
			report.RowsMarkedMissing += len(r.plan.MarkMissing)
		}
		out := r
		if len(out.Changes) > rfMaxChangesPerBook {
			out.Changes = out.Changes[:rfMaxChangesPerBook]
		}
		if len(out.Candidates) > rfMaxChangesPerBook {
			out.Candidates = out.Candidates[:rfMaxChangesPerBook]
		}
		report.Books = append(report.Books, out)
	}
}

// writeRFReport writes every planned row change (and every ambiguous book as
// one line) as TSV: the result lists at most rfMaxChangesPerBook rows per
// book, and a 330-chapter book's full list belongs in a file.
func writeRFReport(path string, books []rfBookResult) error {
	clean := strings.NewReplacer("\t", " ", "\n", " ", "\r", " ").Replace
	var b strings.Builder
	b.WriteString("book_id\tdecision\treason\toutcome\tfile_id\taction\told_path\tnew_path\told_itunes_path\tnew_itunes_path\n")
	for _, r := range books {
		if r.plan == nil {
			fmt.Fprintf(&b, "%s\t%s\t%s\t%s\t\t\t%s\t\t\t\n", r.BookID, r.Decision, clean(r.Reason), r.Outcome, clean(r.Folder))
			continue
		}
		ids := make([]string, 0, len(r.plan.OldPaths))
		for id := range r.plan.OldPaths {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			old := r.plan.OldPaths[id]
			action, newPath := rfActionMarkMissing, ""
			if t, ok := r.plan.Repoints[id]; ok {
				action, newPath = rfActionRepoint, t
			}
			oldIT, newIT := "", ""
			if want, ok := r.plan.ITunesNew[id]; ok {
				oldIT, newIT = r.plan.ITunesOld[id].Path, want
			}
			fmt.Fprintf(&b, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", r.BookID, r.Decision, clean(r.Reason), r.Outcome,
				id, action, clean(old), clean(newPath), clean(oldIT), clean(newIT))
		}
	}
	return library.WriteReportFile(path, []byte(b.String()), library.FileMode)
}

// Every method rfStore needs is on database.Store, so a
// Store-embedding decorator satisfies the runtime assertion above.
var _ rfStore = database.Store(nil)
