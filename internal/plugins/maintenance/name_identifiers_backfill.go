// file: internal/plugins/maintenance/name_identifiers_backfill.go
// version: 1.0.1
// guid: 449c6134-229e-40c6-80e3-9c1518c4b147
// last-edited: 2026-12-02

package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/applygate"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/nameident"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	"github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

// nameIdentifiersBackfillID is the op id.
const nameIdentifiersBackfillID = "maintenance.name-identifiers-backfill"

// maintenance.name-identifiers-backfill fills Book.NameIdentifiers for books
// the scanner has not rewritten since the field existed.
//
// The scanner reads an ASIN and an ISBN out of a book's file and folder names
// (internal/nameident) only when a scan rewrites the book's row, so most of
// the library has none, and the metadata identifier stage
// (internal/metafetch/identifier_stage.go) has nothing to read for it. This op
// runs the same extraction over every book and stores the result.
//
// 🔴 What it writes: Book.NameIdentifiers, and nothing else. Never the book's
// own ASIN, ISBN10 or ISBN13 (a name is EVIDENCE of an edition, not proof of
// one), never a tag, never a book_file row, never a file. The field is filled
// only when the book has none stored: a value already there is left alone
// (counted already_set_equal / already_set_differs), so a rerun changes
// nothing and the scanner's later rewrite is the only thing that refreshes one.
//
// 🔴 What it reads: the book's book_file rows (GetBookFiles), never
// book.file_path. The scanner's own extraction also reads the book's FilePath;
// this op deliberately does not, so a stale or folder-shaped book.file_path
// cannot put an identifier on a book. A book with no live book_file row is
// counted skipped_no_files and gets nothing. A row for a file that is missing
// on disk still counts: its NAME is the evidence, and the op touches no file.
//
// 🔴 The gate, the same shape as metafetch.asin-backfill's:
//
//	preview  (the default, dry_run omitted or true) walks the library, writes
//	         nothing, and returns every proposal (book id, values, sources)
//	         plus sample_book_ids: 20 of them, spread evenly through the
//	         id-sorted proposals, so the sample is not the oldest 20.
//	live     (dry_run=false) takes EXPLICIT book_ids only and refuses a run
//	         with none. The 20 sample ids are judged against the preview
//	         first, then run live; the apply is the preview's proposal ids in
//	         chunks. There is no whole-library live mode.
//
// Doctor Who, Big Finish, Torchwood and Battlestar Galactica books are skipped
// by a code guard (counted skipped_manual_only), preview and live alike, and
// the guard runs again on the fresh row immediately before a write. The first
// three come from applygate.BookManualOnly (the whole-book check: row, series,
// credits, tags, every file path); Battlestar Galactica has no entry in
// internal/franchise, so this op carries its own match (nameIdentIsBSG) over
// the title, series name, every path and the transcribed fields. A guard read
// that fails leaves the book alone and counts skipped_guard_error: it is never
// read as "not held".
//
// Concurrency: the books are processed in disjoint chunks through
// registry.RunItems with an explicit Concurrency (runtime.NumCPU by default).
// No two workers can touch the same book. A write is ModifyBookPreservingUpdatedAt,
// ModifyBook that leaves UpdatedAt alone: it serialises with the scanner's own
// write of the same book on the per-book lock and re-reads the row under it, so
// neither can revert the other. The stamp is left alone because metadata.batch-save
// skips a book only when UpdatedAt is not after LastWrittenAt, and no tag carries
// NameIdentifiers: a stamped write would make the next batch-save rewrite
// identical tags into the audio files of every book this op filled.

const (
	// nameIdentChunkSize is how many books one work item names.
	nameIdentChunkSize = 100
	// nameIdentWalkPageSize is the listing page. The Complete listing is paged
	// by offset; the whole set is read before any book is processed so the
	// processing order does not depend on the store's page order.
	nameIdentWalkPageSize = 5000
	// nameIdentSampleSize is the sample the preview proposes (the owner's
	// 20-book rule for identifier backfills).
	nameIdentSampleSize = 20
	// nameIdentProposalCap bounds the rows a result keeps. Counts stay exact;
	// when the cap binds, proposals_dropped says so and the list is NOT a
	// complete apply list (slice the preview with after_book_id and limit).
	nameIdentProposalCap = 5000
	// nameIdentMaxLiveIDs bounds one live run's book_ids.
	nameIdentMaxLiveIDs = 5000
	// nameIdentMaxWorkers is the ceiling on the workers param.
	nameIdentMaxWorkers = 64
)

// nameIdentifiersBackfillHelp is the op's Description.
const nameIdentifiersBackfillHelp = "Fills Book.NameIdentifiers (an ASIN and an ISBN-13 read out of the book's file and folder names) for books the scanner has not rewritten since the field existed, so the metadata identifier stage has evidence to search by. " +
	"Reads each book's book_file rows (never book.file_path) through the same extraction the scanner uses, and writes ONLY NameIdentifiers: never the book's ASIN, ISBN10 or ISBN13, never a tag, a file or a book_file row. " +
	"Fills only a book that has none stored; a stored value is left alone and counted (already_set_equal, already_set_differs), so a rerun changes nothing. " +
	"Doctor Who, Big Finish, Torchwood and Battlestar Galactica books are skipped by a code guard (skipped_manual_only); a guard read that fails skips the book (skipped_guard_error). " +
	"dry_run defaults to true: the preview writes nothing and returns every proposal (book_id, title, asin, isbn13 and their sources) plus sample_book_ids, 20 proposals spread evenly through the id-sorted list. " +
	"A live run (dry_run=false) takes explicit book_ids only (at most 5000) and refuses a run with none: judge the 20 sample ids against the preview, run them live, then apply the preview's ids in chunks. " +
	"Preview-only params: after_book_id and limit slice the walk (proposals are capped at 5000 and proposals_dropped reports any that did not fit). Params: dry_run, book_ids, after_book_id, limit, workers."

// Per-book outcomes. Every book that enters a run gets exactly one.
const (
	nameIdentNotFound        = "not_found"
	nameIdentRetired         = "skipped_retired"
	nameIdentManualOnly      = "skipped_manual_only"
	nameIdentGuardError      = "skipped_guard_error"
	nameIdentNoFiles         = "skipped_no_files"
	nameIdentReadFailed      = "read_failed"
	nameIdentNothingFound    = "no_identifiers"
	nameIdentSetEqual        = "already_set_equal"
	nameIdentSetDiffers      = "already_set_differs"
	nameIdentWouldWrite      = "would_write"
	nameIdentWritten         = "written"
	nameIdentFilledMeanwhile = "filled_meanwhile"
	nameIdentWriteFailed     = "write_failed"
)

// nameIdentifiersBackfillParams: dry_run omitted means PREVIEW.
type nameIdentifiersBackfillParams struct {
	opmode.DryRunParams
	// BookIDs limits the run to these books. Required for a live run.
	BookIDs []string `json:"book_ids,omitempty"`
	// AfterBookID and Limit slice a PREVIEW walk (ids sort ascending): start
	// after this id, examine at most Limit books (0 = no cap). A live run
	// refuses both.
	AfterBookID string `json:"after_book_id,omitempty"`
	Limit       int    `json:"limit,omitempty"`
	// Workers is the pool size (default runtime.NumCPU, clamped 1..64).
	Workers int `json:"workers,omitempty"`
}

// nameIdentRow is one proposal (preview) or one write (live). The stored value
// before a write is always unset: the op fills only an empty field.
type nameIdentRow struct {
	BookID string `json:"book_id"`
	// Title is the book's title at read time, so the 20 sample rows can be
	// judged against the preview without a lookup per book.
	Title      string `json:"title,omitempty"`
	ASIN       string `json:"asin,omitempty"`
	ASINSource string `json:"asin_source,omitempty"`
	ISBN13     string `json:"isbn13,omitempty"`
	ISBNSource string `json:"isbn_source,omitempty"`
}

// nameIdentifiersBackfillResult is what the op reports, preview or live.
type nameIdentifiersBackfillResult struct {
	DryRun bool `json:"dry_run"`
	// Scanned is the books that entered the run (every outcome below sums to it).
	Scanned int64 `json:"scanned"`

	NotFound        int64 `json:"not_found"`
	SkippedRetired  int64 `json:"skipped_retired"`
	SkippedManual   int64 `json:"skipped_manual_only"`
	SkippedGuardErr int64 `json:"skipped_guard_error"`
	SkippedNoFiles  int64 `json:"skipped_no_files"`
	ReadFailed      int64 `json:"read_failed"`
	NoIdentifiers   int64 `json:"no_identifiers"`
	AlreadyEqual    int64 `json:"already_set_equal"`
	AlreadyDiffers  int64 `json:"already_set_differs"`
	WouldWrite      int64 `json:"would_write"`
	Written         int64 `json:"written"`
	FilledMeanwhile int64 `json:"filled_meanwhile"`
	WriteFailed     int64 `json:"write_failed"`

	// Of the books that carry (or would carry) something: how many hold an ASIN
	// and how many an ISBN-13.
	WithASIN int64 `json:"with_asin"`
	WithISBN int64 `json:"with_isbn13"`

	// Rows are the proposals (preview) or the books written (live), by book id,
	// at most nameIdentProposalCap. ProposalsDropped counts the rest.
	Rows             []nameIdentRow `json:"rows"`
	ProposalsDropped int64          `json:"proposals_dropped"`
	// SampleBookIDs is the preview's 20-book sample (empty on a live run). It
	// spans ALL proposals, so when the cap binds a sampled id can be one the
	// capped Rows list does not carry.
	SampleBookIDs []string `json:"sample_book_ids,omitempty"`
	// SliceNextAfter, on a sliced preview that hit its limit, is the id to pass
	// as after_book_id for the next slice.
	SliceNextAfter string `json:"slice_next_after,omitempty"`
}

// nameIdentReads is every read the op makes. The guard's readers are here too
// so a fake can fail any of them.
type nameIdentReads interface {
	GetAllBooksCoreComplete(limit, offset int) ([]database.BookCore, error)
	GetBookByID(id string) (*database.Book, error)
	GetBookFiles(bookID string) ([]database.BookFile, error)
	GetSeriesByID(id int) (*database.Series, error)
	database.BookAuthorReader
}

// nameIdentWriter is the op's one write: ModifyBook without the UpdatedAt stamp
// (see the Concurrency note above). It is the store capability
// database.BookModifierPreservingUpdatedAt, not ModifyBook, on purpose: a writer
// that could only offer ModifyBook must not satisfy it.
type nameIdentWriter interface {
	ModifyBookPreservingUpdatedAt(id string, fn func(*database.Book) error) (*database.Book, error)
}

// nameIdentEnv is what the core reaches the world through.
type nameIdentEnv struct {
	reads    nameIdentReads
	tags     applygate.ManualOnlyTagReader
	writer   nameIdentWriter // nil on a preview
	reporter sdk.Reporter
	// workers is the pool size; 0 means runtime.NumCPU().
	workers int
}

func (p *Plugin) nameIdentifiersBackfillDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:           nameIdentifiersBackfillID,
		Preview:      sdk.PreviewSpec{Params: nameIdentifiersBackfillParams{}},
		Liveness:     sdk.LivenessRunItems,
		Plugin:       "maintenance",
		DisplayName:  "Backfill identifiers read from file and folder names",
		Description:  nameIdentifiersBackfillHelp,
		ResumePolicy: sdk.ResumeDrop,
		// A restart has nothing to resume: the live path takes explicit ids and
		// fills only empty fields, so running the same ids again changes nothing.
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  nameIdentifiersBackfillID,
		Writes:          []sdk.Resource{sdk.ResBooks},
		Cancellable:     true,
		Isolate:         false,
		Timeout:         2 * time.Hour,
		ProgressTimeout: 10 * time.Minute,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runNameIdentifiersBackfill,
	}
}

func (p *Plugin) runNameIdentifiersBackfill(ctx context.Context, rawParams json.RawMessage, reporter sdk.Reporter) error {
	store := p.deps.OpsStore()
	if store == nil {
		return fmt.Errorf("database not initialized")
	}
	var params nameIdentifiersBackfillParams
	if len(rawParams) > 0 && string(rawParams) != "null" {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("%s: decode params: %w", nameIdentifiersBackfillID, err)
		}
	}
	dryRun, err := opmode.ResolveDryRun(nameIdentifiersBackfillID, params.DryRun, params.DryRunCamel)
	if err != nil {
		return err
	}
	env := nameIdentEnv{reads: store, tags: p.deps.BookTagReader(), reporter: reporter, workers: params.Workers}
	if !dryRun {
		// Resolved with AsCapability because the store is not Store (it may be
		// wrapped by a decorator that hides capabilities). A store without it is
		// refused, never written with ModifyBook: that would stamp UpdatedAt and
		// bring back the batch-save rewrite this write exists to avoid.
		w, ok := database.AsCapability[database.BookModifierPreservingUpdatedAt](store)
		if !ok {
			return fmt.Errorf("%s: the store cannot write a book without stamping UpdatedAt (no ModifyBookPreservingUpdatedAt); refusing a live run", nameIdentifiersBackfillID)
		}
		env.writer = w
	}
	res, err := nameIdentifiersBackfillCore(ctx, params, dryRun, env)
	if serr := registry.ReporterSetResult(reporter, res); serr != nil {
		reporter.Logger().Warn("name-identifiers-backfill: could not persist result data", "err", serr)
	}
	return err
}

// nameIdentTally is the run's shared state. Counters are atomics (the progress
// label reads them from inside the workers); the rows take a mutex.
type nameIdentTally struct {
	processed, notFound, retired, manual, guardErr, noFiles, readFailed atomic.Int64
	nothing, equal, differs, wouldWrite, written, filled, writeFailed   atomic.Int64
	withASIN, withISBN                                                  atomic.Int64

	mu   sync.Mutex
	rows []nameIdentRow
}

func (t *nameIdentTally) addRow(r nameIdentRow) {
	t.mu.Lock()
	t.rows = append(t.rows, r)
	t.mu.Unlock()
}

// record moves the counter for one book's outcome (a nameIdent* key).
func (t *nameIdentTally) record(outcome string) {
	switch outcome {
	case nameIdentNotFound:
		t.notFound.Add(1)
	case nameIdentRetired:
		t.retired.Add(1)
	case nameIdentManualOnly:
		t.manual.Add(1)
	case nameIdentGuardError:
		t.guardErr.Add(1)
	case nameIdentNoFiles:
		t.noFiles.Add(1)
	case nameIdentReadFailed:
		t.readFailed.Add(1)
	case nameIdentNothingFound:
		t.nothing.Add(1)
	case nameIdentSetEqual:
		t.equal.Add(1)
	case nameIdentSetDiffers:
		t.differs.Add(1)
	case nameIdentWouldWrite:
		t.wouldWrite.Add(1)
	case nameIdentWritten:
		t.written.Add(1)
	case nameIdentFilledMeanwhile:
		t.filled.Add(1)
	case nameIdentWriteFailed:
		t.writeFailed.Add(1)
	default:
		panic("name-identifiers: unknown outcome " + outcome)
	}
}

func (t *nameIdentTally) result(dryRun bool) nameIdentifiersBackfillResult {
	res := nameIdentifiersBackfillResult{
		DryRun: dryRun, Scanned: t.processed.Load(),
		NotFound: t.notFound.Load(), SkippedRetired: t.retired.Load(), SkippedManual: t.manual.Load(),
		SkippedGuardErr: t.guardErr.Load(), SkippedNoFiles: t.noFiles.Load(), ReadFailed: t.readFailed.Load(),
		NoIdentifiers: t.nothing.Load(), AlreadyEqual: t.equal.Load(), AlreadyDiffers: t.differs.Load(),
		WouldWrite: t.wouldWrite.Load(), Written: t.written.Load(), FilledMeanwhile: t.filled.Load(),
		WriteFailed: t.writeFailed.Load(), WithASIN: t.withASIN.Load(), WithISBN: t.withISBN.Load(),
	}
	t.mu.Lock()
	rows := slices.Clone(t.rows)
	t.mu.Unlock()
	sort.Slice(rows, func(i, j int) bool { return rows[i].BookID < rows[j].BookID })
	// The sample is drawn from every proposal, BEFORE the cap trims the list:
	// sampling the trimmed rows would only ever see the lowest ids of a
	// whole-library preview that overflowed the cap.
	if dryRun {
		res.SampleBookIDs = nameIdentSample(rows, nameIdentSampleSize)
	}
	if len(rows) > nameIdentProposalCap {
		res.ProposalsDropped = int64(len(rows) - nameIdentProposalCap)
		rows = rows[:nameIdentProposalCap]
	}
	res.Rows = rows
	if rows == nil {
		res.Rows = []nameIdentRow{}
	}
	return res
}

// nameIdentSample picks up to n ids spread evenly through the id-sorted rows:
// index i*len/n, so the sample covers the whole id range and is the same on two
// runs over the same proposals. Rows are already sorted by id.
func nameIdentSample(rows []nameIdentRow, n int) []string {
	if n <= 0 || len(rows) == 0 {
		return nil
	}
	if len(rows) <= n {
		out := make([]string, len(rows))
		for i, r := range rows {
			out[i] = r.BookID
		}
		return out
	}
	out := make([]string, 0, n)
	for i := range n {
		out = append(out, rows[i*len(rows)/n].BookID)
	}
	return out
}

// nameIdentifiersBackfillCore is the whole run. It returns the result even on
// error so a failed run still reports what it did.
func nameIdentifiersBackfillCore(ctx context.Context, params nameIdentifiersBackfillParams, dryRun bool, env nameIdentEnv) (nameIdentifiersBackfillResult, error) {
	fail := func(err error) (nameIdentifiersBackfillResult, error) {
		return nameIdentifiersBackfillResult{DryRun: dryRun, Rows: []nameIdentRow{}}, err
	}
	if env.reads == nil {
		return fail(errors.New("database not initialized"))
	}
	live := !dryRun
	ids := dedupeIDs(params.BookIDs)
	if live {
		// The gate. A whole-library live run does not exist: the owner's rule is
		// a preview, a judged sample, then an apply of the previewed ids.
		if len(ids) == 0 {
			return fail(fmt.Errorf("%s: a live run takes explicit book_ids from a preview; "+
				"run the preview, judge its sample_book_ids, then pass ids with dry_run=false", nameIdentifiersBackfillID))
		}
		if len(ids) > nameIdentMaxLiveIDs {
			return fail(fmt.Errorf("%s: %d book_ids exceeds the live limit of %d; send them in chunks",
				nameIdentifiersBackfillID, len(ids), nameIdentMaxLiveIDs))
		}
		if params.AfterBookID != "" || params.Limit != 0 {
			return fail(fmt.Errorf("%s: after_book_id and limit slice a preview; a live run takes book_ids only", nameIdentifiersBackfillID))
		}
		if env.writer == nil {
			return fail(fmt.Errorf("%s: the store cannot write books; refusing a live run", nameIdentifiersBackfillID))
		}
	}
	if params.Limit < 0 {
		return fail(fmt.Errorf("%s: limit must not be negative", nameIdentifiersBackfillID))
	}

	cores, notFound, nextAfter, err := nameIdentSelect(env.reads, ids, params)
	if err != nil {
		return fail(err)
	}
	tally := &nameIdentTally{}
	tally.notFound.Store(notFound)
	tally.processed.Add(notFound)

	workers := params.Workers
	if env.workers > 0 {
		workers = env.workers
	}
	if workers < 1 {
		workers = runtime.NumCPU()
	}
	workers = min(workers, nameIdentMaxWorkers)

	chunks := make([][]database.BookCore, 0, (len(cores)+nameIdentChunkSize-1)/nameIdentChunkSize)
	for i := 0; i < len(cores); i += nameIdentChunkSize {
		chunks = append(chunks, cores[i:min(i+nameIdentChunkSize, len(cores))])
	}
	mark := "[preview] "
	if live {
		mark = ""
	}
	opts := registry.RunItemsOptions{
		Concurrency: workers,
		// A failed chunk must not stop the others.
		ErrMode:       registry.ErrModeCollect,
		ProgressTotal: len(chunks),
		// Label runs inside the worker goroutines, so it reads only atomics.
		Label: func(i, total int) string {
			return mark + fmt.Sprintf("Name identifiers — chunk %d/%d, %d books processed, %d to write", i+1, total, tally.processed.Load(), tally.wouldWrite.Load()+tally.written.Load())
		},
	}
	runErr := registry.RunItems(ctx, env.reporter, chunks, func(ctx context.Context, chunk []database.BookCore) error {
		for i := range chunk {
			if err := ctx.Err(); err != nil {
				return err
			}
			tally.record(nameIdentOne(env, &chunk[i], live, tally))
			tally.processed.Add(1)
		}
		return nil
	}, opts)

	res := tally.result(dryRun)
	res.SliceNextAfter = nextAfter
	if runErr == nil && res.ReadFailed+res.WriteFailed > 0 {
		runErr = fmt.Errorf("%s: %d books could not be read and %d could not be written; a rerun retries them",
			nameIdentifiersBackfillID, res.ReadFailed, res.WriteFailed)
	}
	return res, runErr
}

func dedupeIDs(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	var out []string
	for _, id := range in {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// nameIdentSelect returns the books the run covers, sorted by id: the named
// books (a missing id is counted, not an error), or the whole library read
// through the Complete listing (a short memdb falls through to the
// authoritative scan and a failed scan is an error, never a shorter list),
// sliced by after_book_id and limit. next is the id to pass as after_book_id
// when a limit cut the walk short.
func nameIdentSelect(r nameIdentReads, ids []string, params nameIdentifiersBackfillParams) (cores []database.BookCore, notFound int64, next string, err error) {
	if len(ids) > 0 {
		for _, id := range ids {
			b, gerr := r.GetBookByID(id)
			if gerr != nil {
				return nil, 0, "", fmt.Errorf("%s: read book %s: %w", nameIdentifiersBackfillID, id, gerr)
			}
			if b == nil {
				notFound++
				continue
			}
			cores = append(cores, b.Core())
		}
		return cores, notFound, "", nil
	}
	for offset := 0; ; offset += nameIdentWalkPageSize {
		page, gerr := r.GetAllBooksCoreComplete(nameIdentWalkPageSize, offset)
		if gerr != nil {
			return nil, 0, "", fmt.Errorf("%s: list books at offset %d: %w", nameIdentifiersBackfillID, offset, gerr)
		}
		cores = append(cores, page...)
		if len(page) < nameIdentWalkPageSize {
			break
		}
	}
	sort.Slice(cores, func(i, j int) bool { return cores[i].ID < cores[j].ID })
	// The pages are read by offset over a library that can change under the walk,
	// so a book can come back on two pages. A duplicate would be scanned, counted
	// and proposed twice (and written twice by a live run's apply list).
	cores = slices.CompactFunc(cores, func(a, b database.BookCore) bool { return a.ID == b.ID })
	if params.AfterBookID != "" {
		cores = cores[sort.Search(len(cores), func(i int) bool { return cores[i].ID > params.AfterBookID }):]
	}
	if params.Limit > 0 && len(cores) > params.Limit {
		next = cores[params.Limit-1].ID
		cores = cores[:params.Limit]
	}
	return cores, 0, next, nil
}

// nameIdentBSGRe names Battlestar Galactica in any case, with `_`, `.` or `-`
// between the words ("Battlestar_Galactica", "battlestar.galactica").
var nameIdentBSGRe = regexp.MustCompile(`(?i)battlestar[\s._-]*galactica`)

// nameIdentIsBSG reports whether any value names Battlestar Galactica.
// internal/franchise has no entry for it, and adding one changes detection for
// every bulk op and the tag-franchise fixer, which is not this op's decision
// (see the todo fragment); the guard is local to this op.
func nameIdentIsBSG(values ...string) bool {
	for _, v := range values {
		if v != "" && nameIdentBSGRe.MatchString(v) {
			return true
		}
	}
	return false
}

// nameIdentGuard decides whether the book is one the owner applies by hand.
// held is Doctor Who / Big Finish / Torchwood (applygate.BookManualOnly: row,
// series, credits, tags, every file path) or Battlestar Galactica. err means
// the check could not be done; the caller leaves the book alone. files are the
// rows the caller already read, so the check sees the rows the extraction does.
func nameIdentGuard(env nameIdentEnv, book *database.Book, files []database.BookFile) (held bool, err error) {
	r := applygate.ManualOnlyReaders{
		Files: applygate.ManualOnlyFilesByBook{book.ID: files}, Series: env.reads, Authors: env.reads, Tags: env.tags,
	}
	held, _, err = applygate.BookManualOnly(r, book)
	if err != nil || held {
		return held, err
	}
	vals := []string{book.Title, book.FilePath, strDerefOrEmpty(book.TranscribedTitle), strDerefOrEmpty(book.TranscribedAuthor)}
	for _, f := range files {
		vals = append(vals, f.FilePath, f.ITunesPath)
	}
	if book.SeriesID != nil {
		sr, serr := env.reads.GetSeriesByID(*book.SeriesID)
		if serr != nil {
			return false, fmt.Errorf("could not read the series for the Battlestar Galactica check: %w", serr)
		}
		if sr != nil {
			vals = append(vals, sr.Name)
		}
	}
	return nameIdentIsBSG(vals...), nil
}

func strDerefOrEmpty(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// nameIdentUnset reports whether a stored NameIdentifiers holds nothing.
func nameIdentUnset(n *database.NameIdentifiers) bool {
	return n == nil || (n.ASIN == "" && n.ISBN13 == "")
}

// errNameIdentFilled and errNameIdentRetired end a write whose precondition
// stopped holding between the read and the lock.
var (
	errNameIdentFilled  = errors.New("name identifiers filled by another writer")
	errNameIdentRetired = errors.New("book retired during the run")
)

// nameIdentOne classifies one book and, on a live run, writes it. It returns
// the book's one outcome (a nameIdent* key); the caller records it with
// nameIdentTally.record, so exactly one outcome counter moves per book.
func nameIdentOne(env nameIdentEnv, core *database.BookCore, live bool, t *nameIdentTally) string {
	if core.IsRetired() {
		return nameIdentRetired
	}
	book := core.ToBook()
	files, err := env.reads.GetBookFiles(core.ID)
	if err != nil {
		return nameIdentReadFailed
	}
	// The guard first, so a Doctor Who book with no files is counted as what it
	// is, and a book held by the owner is never inspected further.
	held, gerr := nameIdentGuard(env, &book, files)
	switch {
	case gerr != nil:
		return nameIdentGuardError
	case held:
		return nameIdentManualOnly
	}
	want, outcome := nameIdentWant(files)
	if outcome != "" {
		return outcome
	}
	if !nameIdentUnset(core.NameIdentifiers) {
		if *core.NameIdentifiers == want {
			return nameIdentSetEqual
		}
		return nameIdentSetDiffers
	}
	if !live {
		t.countKinds(want)
		t.addRow(nameIdentRowOf(core, want))
		return nameIdentWouldWrite
	}

	// Live: the guard again on the fresh row (a tag, a credit or a file added
	// since the read still holds the book), then the compare-and-set write.
	fresh, ferr := env.reads.GetBookByID(core.ID)
	if ferr != nil {
		return nameIdentReadFailed
	}
	if fresh == nil {
		return nameIdentNotFound
	}
	freshFiles, ferr := env.reads.GetBookFiles(core.ID)
	if ferr != nil {
		return nameIdentReadFailed
	}
	if held, gerr := nameIdentGuard(env, fresh, freshFiles); gerr != nil {
		return nameIdentGuardError
	} else if held {
		return nameIdentManualOnly
	}
	// What is written is extracted from the rows the guard just cleared, not from
	// the first read's: a file added, renamed or removed since then changes the
	// evidence, and the value stored must be the value of the rows checked.
	want, outcome = nameIdentWant(freshFiles)
	if outcome != "" {
		return outcome
	}
	written, werr := env.writer.ModifyBookPreservingUpdatedAt(core.ID, func(cur *database.Book) error {
		if cur.IsRetired() {
			return errNameIdentRetired
		}
		if !nameIdentUnset(cur.NameIdentifiers) {
			return errNameIdentFilled
		}
		// The one field this op writes.
		cur.NameIdentifiers = &database.NameIdentifiers{ASIN: want.ASIN, ASINSource: want.ASINSource, ISBN13: want.ISBN13, ISBNSource: want.ISBNSource}
		return nil
	})
	switch {
	case errors.Is(werr, errNameIdentFilled):
		return nameIdentFilledMeanwhile
	case errors.Is(werr, errNameIdentRetired):
		return nameIdentRetired
	case werr != nil:
		return nameIdentWriteFailed
	case written == nil:
		return nameIdentNotFound
	}
	t.countKinds(want)
	t.addRow(nameIdentRowOf(core, want))
	return nameIdentWritten
}

// nameIdentWant extracts the identifiers from the live book_file rows' paths.
// outcome is "" when there is something to propose, else the book's outcome key
// (skipped_no_files: no row carries a path; no_identifiers: the names hold none).
func nameIdentWant(files []database.BookFile) (want database.NameIdentifiers, outcome string) {
	paths := make([]string, 0, len(files))
	for _, f := range files {
		if f.FilePath != "" {
			paths = append(paths, f.FilePath)
		}
	}
	if len(paths) == 0 {
		return want, nameIdentNoFiles
	}
	found := nameident.Extract(paths...)
	if found.Empty() {
		return want, nameIdentNothingFound
	}
	return database.NameIdentifiers{ASIN: found.ASIN, ASINSource: found.ASINSource, ISBN13: found.ISBN13, ISBNSource: found.ISBNSource}, ""
}

func nameIdentRowOf(core *database.BookCore, w database.NameIdentifiers) nameIdentRow {
	return nameIdentRow{BookID: core.ID, Title: core.Title, ASIN: w.ASIN, ASINSource: w.ASINSource, ISBN13: w.ISBN13, ISBNSource: w.ISBNSource}
}

func (t *nameIdentTally) countKinds(w database.NameIdentifiers) {
	if w.ASIN != "" {
		t.withASIN.Add(1)
	}
	if w.ISBN13 != "" {
		t.withISBN.Add(1)
	}
}
