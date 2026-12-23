// file: internal/plugins/maintenance/cover_ops.go
// guid: e5a3c8f2-1d7b-4e96-8c40-6b2f9d1a7e35

// Package maintenance — ops maintenance.folder-cover-backfill and
// maintenance.cover-text-read.
//
// folder-cover-backfill gives every book with no cover the cover of another
// entry of the same book (cover_twins.go says which those are), else the picture
// inside its audio, else the image in its own folder (internal/foldercover holds
// the rule). The scanner uses the last two for new books;
// this op covers the library imported before that. Preview by default.
//
// cover-text-read has a vision model read the text on every cover image a book
// has (its stored local cover, its first audio file's embedded picture, its
// folder image) and STORES it per image hash (internal/covertext). It never
// writes book metadata. Preview by default: dry_run=false is what spends model
// time. Resumable by construction: an image whose current-prompt read is
// stored is skipped, so a rerun after a stop continues where it left off, and
// failed reads are stored with their error and retried.
package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/booklock"

	"github.com/falkcorp/audiobook-organizer/internal/books/aicall"
	"github.com/falkcorp/audiobook-organizer/internal/books/aitypes"
	coreai "github.com/falkcorp/mediacore/integrations/ai"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/covers"
	"github.com/falkcorp/audiobook-organizer/internal/covertext"
	"github.com/falkcorp/audiobook-organizer/internal/foldercover"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	"github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
	"github.com/falkcorp/mediacore/tasks"
)

// coverOpParams is shared by both ops.
type coverOpParams struct {
	// DryRun defaults to TRUE when omitted; dry_run is the accepted alias.
	DryRun      *bool `json:"dryRun,omitempty"`
	DryRunSnake *bool `json:"dry_run,omitempty"`
	// BookIDs limits the run to these books.
	BookIDs      []string `json:"bookIds,omitempty"`
	BookIDsSnake []string `json:"book_ids,omitempty"`
	// Limit caps the number of books examined (0 = no cap).
	Limit int `json:"limit"`
	// Workers overrides the worker count (clamped 1-32). Default: NumCPU for
	// the folder-cover op; the pool's llm.cover_art_vision capacity for
	// cover-text-read.
	Workers int `json:"workers"`
	// Force (cover-text-read only) re-reads images that already have a
	// current read.
	Force bool `json:"force"`
}

func parseCoverOpParams(opID string, raw json.RawMessage) (coverOpParams, bool, error) {
	var p coverOpParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &p); err != nil {
			return p, true, fmt.Errorf("invalid params: %w", err)
		}
	}
	dry, err := opmode.ResolveDryRun(opID, p.DryRunSnake, p.DryRun)
	if err != nil {
		return p, true, err
	}
	p.BookIDs = append(p.BookIDs, p.BookIDsSnake...)
	return p, dry, nil
}

// t6g3CoverBookReader is the two reads coverOpBooks makes.
type t6g3CoverBookReader interface {
	GetBookByID(id string) (*database.Book, error)
	GetAllBooksCore(limit int, offset int) ([]database.BookCore, error)
}

// t6g3CoverFolderStore is the foldercover.Store a cover core hands foldercover: its
// reads come from the run's reader and its one write (ModifyBook) from the
// run's writer, so foldercover never holds a path around either (rule R10). A
// nil w is a preview's: foldercover.Evaluate never writes.
type t6g3CoverFolderStore struct {
	r t6g3CoverReader
	w t6g3CoverWriter
}

func (s t6g3CoverFolderStore) GetBookFiles(bookID string) ([]database.BookFile, error) {
	return s.r.GetBookFiles(bookID)
}

func (s t6g3CoverFolderStore) GetMetadataFieldStates(bookID string) ([]database.MetadataFieldState, error) {
	return s.r.GetMetadataFieldStates(bookID)
}

func (s t6g3CoverFolderStore) GetUserPreference(key string) (*database.UserPreference, error) {
	return s.r.GetUserPreference(key)
}

func (s t6g3CoverFolderStore) ModifyBook(id string, fn func(*database.Book) error) (*database.Book, error) {
	if s.w == nil {
		return nil, errors.New("cover: no writer in a preview run")
	}
	return s.w.ModifyBook(id, fn)
}

// t6g3CoverKV is the covertext.KV a cover core hands covertext: reads from the
// run's store, writes through the run's writer.
type t6g3CoverKV struct {
	r t6g3RawReader
	w t6g3CoverWriter
}

func (k t6g3CoverKV) GetRaw(key string) ([]byte, error) { return k.r.GetRaw(key) }

func (k t6g3CoverKV) SetRaw(key string, value []byte) error {
	if k.w == nil {
		return errors.New("cover: no writer in a preview run")
	}
	return k.w.SetRaw(key, value)
}

// t6g3RefuseWhileScan is refuseWhileLibraryScanActive over a store that may
// have no queue (errT6g3NoCapability: HEAD's nil queue, "cannot verify").
func t6g3RefuseWhileScan(r OpQueueReader, opID string) error {
	active, err := r.ListActiveOperationsV2()
	if errors.Is(err, errT6g3NoCapability) {
		return refuseWhileLibraryScanActive(nil, opID)
	}
	return refuseWhileLibraryScanActive(t6g3ListedQueue{active, err}, opID)
}

// t6g3ListedQueue replays one ListActiveOperationsV2 answer.
type t6g3ListedQueue struct {
	rows []database.OperationV2Row
	err  error
}

func (q t6g3ListedQueue) ListActiveOperationsV2() ([]database.OperationV2Row, error) {
	return q.rows, q.err
}

// t6g3CoverOpDefaultWorkers is HEAD's default pool of both cover ops: IO bound, so
// twice the core count, clamped 1-32 like an explicit workers param.
func t6g3CoverOpDefaultWorkers(n int) int { return clampWorkers(n, runtime.NumCPU()*2) }

// coverOpBooks lists the books a cover op examines: the requested ids, or
// every book not marked for deletion, capped at Limit.
func coverOpBooks(store t6g3CoverBookReader, p coverOpParams) ([]database.Book, error) {
	var out []database.Book
	if len(p.BookIDs) > 0 {
		for _, id := range p.BookIDs {
			b, err := store.GetBookByID(id)
			if err != nil {
				return nil, fmt.Errorf("GetBookByID %s: %w", id, err)
			}
			if b != nil {
				out = append(out, *b)
			}
		}
	} else {
		cores, err := store.GetAllBooksCore(0, 0)
		if err != nil {
			return nil, fmt.Errorf("GetAllBooksCore: %w", err)
		}
		for i := range cores {
			if cores[i].MarkedForDeletion != nil && *cores[i].MarkedForDeletion {
				continue
			}
			out = append(out, cores[i].ToBook())
		}
	}
	if p.Limit > 0 && p.Limit < len(out) {
		out = out[:p.Limit]
	}
	return out, nil
}

func clampWorkers(n, def int) int {
	if n <= 0 {
		n = def
	}
	return min(max(n, 1), 32)
}

// ---------------------------------------------------------------------------
// maintenance.folder-cover-backfill
// ---------------------------------------------------------------------------

func (p *Plugin) folderCoverBackfillDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:          "maintenance.folder-cover-backfill",
		Preview:     sdk.PreviewSpec{Params: coverOpParams{}},
		Liveness:    sdk.LivenessRunItems,
		Plugin:      "maintenance",
		DisplayName: "Fill missing covers from the library",
		Description: "For books with no cover, uses the cover of another entry of the same book, else the picture inside the audio file, else the best cover image in the book's own folder " +
			"(.jpg/.jpeg/.png/.bmp/.webp/.gif, any case; named cover/folder/front/album/artwork first, then the largest; " +
			"images under 200 px or named back/spine/disc/etc. are skipped; BMP is stored as JPEG). Never replaces a cover or touches a locked one, and in a folder shared by several books " +
			"only an image named after the book's own file is used. " +
			"Default dry-run previews; set dry_run=false to apply (refused while a library scan runs).",
		// ResumeRequeue: it never replaces a cover, so books covered before the restart are
		// skipped on a re-run.
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.folder-cover-backfill",
		Writes:          []sdk.Resource{sdk.ResBooks},
		Cancellable:     true,
		Timeout:         120 * time.Minute,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runFolderCoverBackfill,
	}
}

// folderCoverOutcomeOrder fixes the summary's order.
var folderCoverOutcomeOrder = []foldercover.Outcome{
	foldercover.OutcomeApplied, foldercover.OutcomeWouldApply, foldercover.OutcomeHasCover,
	foldercover.OutcomeLocked, foldercover.OutcomeLocksUnavailable,
	foldercover.OutcomeNoFolder, foldercover.OutcomeNoCandidate, foldercover.OutcomeRaced, foldercover.OutcomeError,
}

// t6g3FolderCoverBackfillKind is the native kind of maintenance.folder-cover-backfill (F5-08).
const t6g3FolderCoverBackfillKind tasks.Kind = "books.maintenance.folder-cover-backfill"

// folderCoverBackfillEnv is what folderCoverBackfillCore needs from its engine.
type folderCoverBackfillEnv struct {
	t6g3Base
	// ItemsFor returns the per-book loop on a pool of the given size (the
	// core sizes it from the workers param and HEAD's default).
	ItemsFor func(workers int) t6g3ItemsFunc
	// StandDown parks the library scan for a live apply and returns the release,
	// before the first read the apply acts on and so before its first write. Nil
	// means none: HEAD's shell, which refuses while a scan is queued or running
	// (t6g3RefuseWhileScan) and has no stand-down of its own. The native shell
	// always sets it (t6g3NativeStandDown), so a scan that starts after the
	// native run did is parked rather than writing the same rows beside it.
	StandDown func() (release func(), err error)
}

// t6g3NativeStandDown is the native StandDown of the kinds whose live apply must
// park the library scan: rc.StandDown over the scan's concurrency key. The key
// is the owner's (t6g3Deps.StandDownKey); an unset one refuses the apply, as
// credits-backfill's does (a scan writing under an apply is the thing being
// prevented), rather than running unguarded.
func t6g3NativeStandDown(kind tasks.Kind, rc *tasks.RC, key tasks.Key) func() (func(), error) {
	return func() (func(), error) {
		if key == "" {
			return nil, fmt.Errorf("%s: t6g3Deps.StandDownKey is not set; a live apply does not run without the scan stand-down", kind)
		}
		h, err := rc.StandDown(key)
		if err != nil {
			return nil, fmt.Errorf("%s: the library scan did not stand down: %w", kind, err)
		}
		return h.Release, nil
	}
}

// runFolderCoverBackfill is the v2 shell of maintenance.folder-cover-backfill.
//
// HEAD's registry keeps no result of its own, so the fills are only in the log.
func (p *Plugin) runFolderCoverBackfill(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
	params, dryRun, err := parseCoverOpParams(folderCoverBackfillOpID, raw)
	if err != nil {
		return err
	}
	if p.deps.OpsStore() == nil {
		return errT6g3NoStore
	}
	_, err = folderCoverBackfillCore(ctx, params, folderCoverBackfillEnv{
		t6g3Base: p.t6g3HeadBase(ctx, reporter, !dryRun),
		ItemsFor: func(workers int) t6g3ItemsFunc { return t6g3HeadItems(ctx, reporter, workers) },
	})
	return err
}

// coverFill is one book the op filled (or, in a preview, would fill).
type coverFill struct {
	BookID string             `json:"book_id"`
	Source foldercover.Source `json:"source"`
	From   string             `json:"from"`
	// Image is the picture's SHA-256 (embedded and version covers): one picture
	// on many different books is a logo, not a cover.
	Image string `json:"image,omitempty"`
}

// folderCoverResult is the op's persisted result.
type folderCoverResult struct {
	DryRun   bool                        `json:"dry_run"`
	Books    int                         `json:"books"`
	Outcomes map[foldercover.Outcome]int `json:"outcomes"`
	Sources  map[foldercover.Source]int  `json:"sources"`
	Fills    []coverFill                 `json:"fills"`
}

// folderCoverBackfillOpID is HEAD's def ID, which the core's messages carry.
const folderCoverBackfillOpID = "maintenance.folder-cover-backfill"

// folderCoverBackfillKind builds the native kind. HEAD declares a Preview, so
// it runs in either mode (HEAD's dry_run default of true becomes the start
// request's mode). Writes found: ModifyBook on the book's cover fields (the
// books row, the metadata-cache stale stamp and the ident: rows, the shared
// ModifyBook row of kinds_resources.go) and the cover image it stores under
// {library}/.covers (foldercover.Apply -> metadata.StoreCoverImage: bytes on disk,
// written inside the one ModifyBook-bearing core and never through a writer method,
// so `files` has no method row; stack parity review N1), and CreateOperationChange
// (operations), which lets the op revert take a cover back.
// HEAD's `workers` param (clamped 1-32) is carried: the core sizes the pool
// (the param, else twice the cores) and the shell hands that size to
// tasks.RunItems as tasks.Fixed.
func (p *Plugin) folderCoverBackfillKind(deps t6g3Deps, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	eff := tasks.Writes(append(slices.Clone(t6g3ModifyBookWrites), t6g3Res(ops.ResFiles), t6g3Res(ops.ResOperations))...).PerItem(t6g3Res(ops.ResBooks), t6g3Res(ops.ResMetadataCache), t6g3Res(ops.ResIndexes))
	c := t6g3Common(p.folderCoverBackfillDef(), t6g3FolderCoverBackfillKind, eff, sched)
	// HEAD refuses an apply while a library scan runs ("refused while a library
	// scan runs" in the def's description; t6g3RefuseWhileScan). Natively that is a
	// dispatch-time hold, so the run waits for the scan instead of failing.
	c.NotWhile = nativeScanNotWhile()
	return tasks.Task(t6g3FolderCoverBackfillKind, tasks.TaskSpec[json.RawMessage, folderCoverResult]{
		Common: c,
		Run: func(rc *tasks.RC, raw json.RawMessage) (folderCoverResult, error) {
			var params coverOpParams
			if err := t6g3DecodeParams(t6g3FolderCoverBackfillKind, raw, &params, t6g3ModeKeys...); err != nil {
				return folderCoverResult{}, err
			}
			params.BookIDs = append(params.BookIDs, params.BookIDsSnake...)
			base, err := t6g3NativeBase(t6g3FolderCoverBackfillKind, rc, deps, true)
			if err != nil {
				return folderCoverResult{}, err
			}
			if err := t6g3NeedStore(t6g3FolderCoverBackfillKind, base); err != nil {
				return folderCoverResult{}, err
			}
			return folderCoverBackfillCore(rc.Context(), params, folderCoverBackfillEnv{
				t6g3Base:  base,
				StandDown: t6g3NativeStandDown(t6g3FolderCoverBackfillKind, rc, deps.StandDownKey),
				ItemsFor: func(workers int) t6g3ItemsFunc {
					return t6g3NativeItems(rc, tasks.Fixed(workers, "directory reads, image header decodes and one tag read per book: IO bound, sized by the workers param or twice the core count"))
				},
			})
		},
	})
}

// folderCoverBackfillCore is the shared body of both shells.
func folderCoverBackfillCore(ctx context.Context, params coverOpParams, env folderCoverBackfillEnv) (folderCoverResult, error) {
	const opID = folderCoverBackfillOpID
	dryRun := !env.Live
	res := folderCoverResult{DryRun: dryRun, Outcomes: map[foldercover.Outcome]int{}, Sources: map[foldercover.Source]int{}}
	rootDir := env.Store.RootDir()
	if rootDir == "" {
		return res, errors.New("root_dir is not configured; covers are stored under it")
	}
	if dryRun {
		env.Log(slog.LevelInfo, "DRY RUN — no cover is stored and no book is written")
	} else {
		if err := t6g3RefuseWhileScan(env.Store, opID); err != nil {
			return res, err
		}
		if env.StandDown != nil {
			release, err := env.StandDown()
			if err != nil {
				return res, err
			}
			defer release()
		}
	}
	books, err := coverOpBooks(env.Store, params)
	if err != nil {
		return res, err
	}
	twins, err := loadCoverTwins(env.Store)
	if err != nil {
		return res, err
	}
	res.Books = len(books)
	var fcStore foldercover.Store = t6g3CoverFolderStore{r: env.Store, w: env.Writer}
	var (
		mu       sync.Mutex
		examples []string
		failures []string
	)
	// Partitioned by book: the loop hands each book to exactly one worker and
	// each worker writes only that book's row (ModifyBook), so no two workers
	// touch the same row. Two books sharing one image store the same
	// content-addressed file, which StoreCoverImage makes safe.
	gone := 0
	runErr := env.ItemsFor(t6g3CoverOpDefaultWorkers(params.Workers))(len(books), t6g3ItemsOpts{Collect: true}, func(ctx context.Context, i int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		b := books[i]
		if !dryRun {
			release, lockErr := booklock.Hold(ctx, b.ID)
			if lockErr != nil {
				return lockErr
			}
			defer release()

			fresh, err := env.Store.GetBookByID(b.ID)
			if err != nil {
				return err
			}
			if fresh == nil {
				mu.Lock()
				gone++
				mu.Unlock()
				return nil
			}
			b = *fresh
		}
		var plan foldercover.Plan
		if dryRun {
			plan = foldercover.Evaluate(fcStore, &b, rootDir, twins.of(&b))
		} else {
			plan = foldercover.Apply(fcStore, &b, rootDir, twins.of(&b))
		}
		var journalErr error
		if plan.Outcome == foldercover.OutcomeApplied {
			// After the write: a row for a cover never set would be a lie.
			journalErr = database.RecordOperationChange(env.Writer, &database.OperationChange{OperationID: env.OpID, BookID: b.ID,
				ChangeType: "metadata_update", FieldName: "cover_url", NewValue: plan.CoverURL})
		}
		mu.Lock()
		defer mu.Unlock()
		res.Outcomes[plan.Outcome]++
		if plan.Outcome == foldercover.OutcomeApplied || plan.Outcome == foldercover.OutcomeWouldApply {
			res.Sources[plan.Source]++
			fill := coverFill{BookID: b.ID, Source: plan.Source, From: plan.From}
			if plan.Image != nil {
				fill.Image = plan.Image.SHA256()
			}
			res.Fills = append(res.Fills, fill)
			if len(examples) < 10 {
				examples = append(examples, fmt.Sprintf("%s ← %s %s", b.ID, plan.Source, plan.From))
			}
		}
		if plan.Err != nil && len(failures) < 10 {
			failures = append(failures, fmt.Sprintf("%s: %s: %v", b.ID, plan.Outcome, plan.Err))
		}
		if journalErr != nil {
			return fmt.Errorf("book %s: cover set but not journaled: %w", b.ID, journalErr)
		}
		return nil
	})

	mu.Lock()
	defer mu.Unlock()
	parts := make([]string, 0, len(folderCoverOutcomeOrder))
	for _, o := range folderCoverOutcomeOrder {
		parts = append(parts, fmt.Sprintf("%s=%d", o, res.Outcomes[o]))
	}
	if gone > 0 {
		parts = append(parts, fmt.Sprintf("gone=%d", gone))
	}
	for _, src := range []foldercover.Source{foldercover.SourceEmbedded, foldercover.SourceFolder, foldercover.SourceVersion} {
		parts = append(parts, fmt.Sprintf("from_%s=%d", src, res.Sources[src]))
	}
	slices.SortFunc(res.Fills, func(a, b coverFill) int { return strings.Compare(a.BookID, b.BookID) })
	mode := "APPLIED"
	if dryRun {
		mode = "DRY RUN"
	}
	env.Log(slog.LevelInfo, fmt.Sprintf("%s — covers over %d books: %s", mode, len(books), strings.Join(parts, " ")))
	for _, e := range examples {
		env.Log(slog.LevelInfo, "  example: "+e)
	}
	for _, f := range failures {
		env.Log(slog.LevelWarn, "  failed: "+f)
	}
	if runErr == nil && dryRun {
		env.summary(fmt.Sprintf("%d covers would be applied", res.Outcomes[foldercover.OutcomeWouldApply]))
	} else if runErr == nil {
		env.summary(coverOpsRunSummary(res.Outcomes[foldercover.OutcomeApplied], res.Outcomes[foldercover.OutcomeError]))
	}
	return res, runErr
}

// ---------------------------------------------------------------------------
// maintenance.cover-text-read
// ---------------------------------------------------------------------------

// coverTextReader is the vision reader the op uses: books' AI layer in
// production (see SetCoverTextLayer).
type coverTextReader interface {
	Capacity() int
	ReadCoverText(ctx context.Context, image []byte, mimeType string) (*aitypes.CoverTextResult, error)
}

// CoverTextLayer is what the op needs from books' AI layer (*aicall.Layer):
// the vision capacity and the cover-text read (local first, then cloud).
type CoverTextLayer interface {
	CoverTextCapacity() int
	ReadCoverText(ctx context.Context, image []byte, mimeType string) (*aitypes.CoverTextResult, error)
}

var (
	coverTextLayerMu sync.RWMutex
	coverTextLayer   CoverTextLayer
)

// SetCoverTextLayer installs (or, with nil, clears) the AI layer
// maintenance.cover-text-read reads covers through. The server installs books'
// aicall.Layer.
func SetCoverTextLayer(l CoverTextLayer) {
	coverTextLayerMu.Lock()
	defer coverTextLayerMu.Unlock()
	coverTextLayer = l
}

// layerCoverTextReader adapts a CoverTextLayer to coverTextReader. A nil layer
// has no capacity and every read is refused as having no capable endpoint.
type layerCoverTextReader struct{ l CoverTextLayer }

func (r layerCoverTextReader) Capacity() int {
	if r.l == nil {
		return 0
	}
	return r.l.CoverTextCapacity()
}

func (r layerCoverTextReader) ReadCoverText(ctx context.Context, image []byte, mimeType string) (*aitypes.CoverTextResult, error) {
	if r.l == nil {
		return nil, &coreai.NoCapableEndpointError{Capability: "books.cover_art_vision"}
	}
	return r.l.ReadCoverText(ctx, image, mimeType)
}

// newCoverTextReader is a seam for tests.
var newCoverTextReader = func() coverTextReader {
	coverTextLayerMu.RLock()
	defer coverTextLayerMu.RUnlock()
	return layerCoverTextReader{l: coverTextLayer}
}

// coverTextNow is a seam for tests.
var coverTextNow = time.Now

func (p *Plugin) coverTextReadDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:          "maintenance.cover-text-read",
		Preview:     sdk.PreviewSpec{Params: coverOpParams{}},
		Liveness:    sdk.LivenessRunItems,
		Plugin:      "maintenance",
		DisplayName: "Read cover text (vision)",
		Description: "A vision model on the AI pool reads the text on every cover image each book has (its local cover, " +
			"its embedded cover, its folder cover): title, subtitle, authors, narrators, series and number, publisher and " +
			"any other printed text. The text is STORED per image and shown on the book page; no book metadata is changed. " +
			"Needs ai_endpoints_routing on and a pool row ticked for llm.cover_art_vision with the vision feature. " +
			"Resumable: images already read with the current prompt are skipped (force=true re-reads). " +
			"Default dry-run counts the images; set dry_run=false to read them.",
		// ResumeRequeue: images already read with the current prompt are skipped, so a
		// re-run pays only for the rest (force=true re-reads every image).
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.cover-text-read",
		Cancellable:     true,
		Timeout:         24 * time.Hour,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runCoverTextRead,
	}
}

// coverImage is one of a book's cover images in the form sent to the model.
type coverImage struct {
	ref covertext.ImageRef
	img metadata.CoverImage
}

// gatherCoverImages collects a book's distinct cover images. Only reads.
func gatherCoverImages(store foldercover.Store, book *database.Book, rootDir string) ([]coverImage, []error) {
	var (
		out  []coverImage
		errs []error
		seen = map[string]bool{}
	)
	add := func(src covertext.Source, path string, data []byte) {
		ci, err := metadata.NormalizeCoverBytes(data)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s cover %s: %w", src, path, err))
			return
		}
		h := ci.SHA256()
		if seen[h] {
			return
		}
		seen[h] = true
		out = append(out, coverImage{ref: covertext.ImageRef{Hash: h, Source: src, Path: path}, img: ci})
	}

	// Local: the id-named cover, else the file a local cover_url names.
	local := metadata.CoverPathForBook(rootDir, book.ID)
	if local == "" && book.CoverURL != nil {
		if name, ok := strings.CutPrefix(strings.TrimSpace(*book.CoverURL), metadata.LocalCoverURLPrefix); ok &&
			name != "" && !strings.ContainsAny(name, "/\\?#") && !strings.Contains(name, "..") {
			if p, err := covers.FindCoverFile(name, rootDir); err == nil {
				local = p
			}
		}
	}
	if local != "" {
		if data, err := metadata.ReadCoverFile(local); err != nil {
			errs = append(errs, fmt.Errorf("local cover %s: %w", local, err))
		} else {
			add(covertext.SourceLocal, local, data)
		}
	}

	// Embedded: the first present audio file's picture.
	if first, err := foldercover.FirstAudio(store, book); err != nil {
		errs = append(errs, err)
	} else if first != "" {
		if data, _, err := metadata.ExtractCoverArtBytes(first); err == nil && len(data) > 0 {
			add(covertext.SourceEmbedded, first, data)
		}
	}

	// Folder: the image the folder-cover rule selects.
	if fc, err := foldercover.BestFolderImage(store, book); err != nil {
		errs = append(errs, err)
	} else if fc != nil {
		if ci, err := metadata.LoadFolderCover(*fc); err != nil {
			errs = append(errs, fmt.Errorf("folder cover %s: %w", fc.Path, err))
		} else if h := ci.SHA256(); !seen[h] {
			seen[h] = true
			out = append(out, coverImage{ref: covertext.ImageRef{Hash: h, Source: covertext.SourceFolder, Path: fc.Path}, img: ci})
		}
	}
	return out, errs
}

// t6g3CoverTextReadKind is the native kind of maintenance.cover-text-read (F5-08).
const t6g3CoverTextReadKind tasks.Kind = "books.maintenance.cover-text-read"

// coverTextReadOpID is HEAD's def ID, which the core's messages carry.
const coverTextReadOpID = "maintenance.cover-text-read"

// coverTextReadEnv is what coverTextReadCore needs from its engine.
type coverTextReadEnv struct {
	t6g3Base
	// Reader is the vision reader (newCoverTextReader's, a package seam).
	Reader coverTextReader
	// ItemsFor returns the per-book loop on a pool of the given size. The core
	// sizes it: the workers param, else twice the cores for a preview and the
	// vision pool's capacity when live.
	ItemsFor func(workers int) t6g3ItemsFunc
	// Touch stamps the run's liveness clock before a model read (HEAD:
	// registry.TouchLiveness). Nil is none: the native engine has no such clock.
	Touch func()
}

// runCoverTextRead is the v2 shell of maintenance.cover-text-read.
func (p *Plugin) runCoverTextRead(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
	params, dryRun, err := parseCoverOpParams(coverTextReadOpID, raw)
	if err != nil {
		return err
	}
	if p.deps.OpsStore() == nil {
		return errT6g3NoStore
	}
	return coverTextReadCore(ctx, params, coverTextReadEnv{
		t6g3Base: p.t6g3HeadBase(ctx, reporter, !dryRun),
		Reader:   newCoverTextReader(),
		ItemsFor: func(workers int) t6g3ItemsFunc { return t6g3HeadItems(ctx, reporter, workers) },
		Touch:    func() { registry.TouchLiveness(reporter) },
	})
}

// coverTextReadKind builds the native kind. HEAD declares a Preview, so it runs
// in either mode. Writes found: the per-image text records and the per-book
// image index, both raw-key records of the cover-text store (resource
// cover_text, ops.ResCoverText: the store holds derived per-image reads, not
// book metadata); the op never writes a book. The `workers` param and the
// capacity-sized live pool are carried: the core sizes the pool and the native
// shell gives that size to tasks.RunItems as a fixed parallelism, so a read
// never queues behind a semaphore inside an item.
func (p *Plugin) coverTextReadKind(deps t6g3Deps, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	eff := tasks.Writes(t6g3Res(t6g3CoverTextResource))
	return tasks.Task(t6g3CoverTextReadKind, tasks.TaskSpec[json.RawMessage, struct{}]{
		Common: t6g3Common(p.coverTextReadDef(), t6g3CoverTextReadKind, eff, sched),
		Run: func(rc *tasks.RC, raw json.RawMessage) (struct{}, error) {
			var params coverOpParams
			if err := t6g3DecodeParams(t6g3CoverTextReadKind, raw, &params, t6g3ModeKeys...); err != nil {
				return struct{}{}, err
			}
			params.BookIDs = append(params.BookIDs, params.BookIDsSnake...)
			base, err := t6g3NativeBase(t6g3CoverTextReadKind, rc, deps, true)
			if err != nil {
				return struct{}{}, err
			}
			if err := t6g3NeedStore(t6g3CoverTextReadKind, base); err != nil {
				return struct{}{}, err
			}
			return struct{}{}, coverTextReadCore(rc.Context(), params, coverTextReadEnv{
				t6g3Base: base,
				Reader:   newCoverTextReader(),
				ItemsFor: func(workers int) t6g3ItemsFunc {
					return t6g3NativeItems(rc, tasks.Fixed(workers, "vision reads queue on the AI pool: the pool is sized to the vision capacity when live, twice the core count for a preview"))
				},
			})
		},
	})
}

// t6g3CoverTextResource is the Effects resource of the cover-text records
// (the `cover_text:` and `cover_text_book:` key families), the ops.ResCoverText
// constant F5-06 added to pkg/ops/effects.go.
const t6g3CoverTextResource = ops.ResCoverText

// coverTextReadCore is the shared body of both shells.
func coverTextReadCore(ctx context.Context, params coverOpParams, env coverTextReadEnv) error {
	const opID = coverTextReadOpID
	dryRun := !env.Live
	rootDir := env.Store.RootDir()
	reader := env.Reader
	workers := t6g3CoverOpDefaultWorkers(params.Workers)
	if dryRun {
		env.Log(slog.LevelInfo, "DRY RUN — no image is sent to a model and nothing is stored")
	} else {
		capacity := reader.Capacity()
		if capacity == 0 {
			return fmt.Errorf("%s: no AI endpoint can read cover text: turn ai_endpoints_routing on and tick llm.cover_art_vision "+
				"(with the vision feature and a capability_models entry) on the pool rows", opID)
		}
		// Size to what the pool can actually run. More workers than slots
		// only queue; a vision model sharing a node with the text model swaps
		// on every request, so over-subscribing is worse than useless.
		workers = clampWorkers(params.Workers, capacity)
	}
	books, err := coverOpBooks(env.Store, params)
	if err != nil {
		return err
	}
	var fcStore foldercover.Store = t6g3CoverFolderStore{r: env.Store, w: nil}
	var kv covertext.KV = t6g3CoverKV{r: env.Store, w: env.Writer}

	var (
		mu                                            sync.Mutex
		claimed                                       = map[string]bool{}
		booksWithImages, images, current, toRead      int
		readOK, readFailed, gatherErrs, indexWriteErr int
		failures                                      []string
	)
	claim := func(h string) bool {
		mu.Lock()
		defer mu.Unlock()
		if claimed[h] {
			return false
		}
		claimed[h] = true
		return true
	}
	note := func(f func()) {
		mu.Lock()
		defer mu.Unlock()
		f()
	}

	// Partitioned by book, and each distinct image by hash: claim() hands a
	// hash to exactly one worker, so a cover shared by many books is read once
	// and no two workers write the same record. Each record is written as its
	// read lands, so a stop loses at most the reads in flight.
	runErr := env.ItemsFor(workers)(len(books), t6g3ItemsOpts{
		Collect: true,
		// Above the per-attempt vision timeout, so a read that fails over
		// once still fits.
		ItemTimeout: 3*aicall.CoverTextAttemptTimeout + time.Minute,
	}, func(ctx context.Context, i int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		b := books[i]
		imgs, errs := gatherCoverImages(fcStore, &b, rootDir)
		note(func() {
			gatherErrs += len(errs)
			if len(imgs) > 0 {
				booksWithImages++
			}
		})
		if len(imgs) == 0 {
			return nil
		}
		if !dryRun {
			idx := &covertext.BookIndex{BookID: b.ID, UpdatedAt: coverTextNow().UTC()}
			for _, ci := range imgs {
				idx.Images = append(idx.Images, ci.ref)
			}
			if err := covertext.PutBook(kv, idx); err != nil {
				note(func() { indexWriteErr++ })
				return fmt.Errorf("store cover index for %s: %w", b.ID, err)
			}
		}
		for _, ci := range imgs {
			if !claim(ci.ref.Hash) {
				continue
			}
			prev, err := covertext.Get(kv, ci.ref.Hash)
			if err != nil {
				return fmt.Errorf("read cover text %s: %w", ci.ref.Hash, err)
			}
			note(func() { images++ })
			if prev.Current() && !params.Force {
				note(func() { current++ })
				continue
			}
			note(func() { toRead++ })
			if dryRun {
				continue
			}
			if env.Touch != nil {
				env.Touch()
			}
			rec := &covertext.Record{Hash: ci.ref.Hash, PromptVersion: covertext.PromptVersion, Attempts: 1}
			if prev != nil {
				rec.Attempts = prev.Attempts + 1
			}
			res, rerr := reader.ReadCoverText(ctx, ci.img.Data, ci.img.MIMEType)
			if rerr != nil && ctx.Err() != nil {
				return ctx.Err() // cancelled mid-read: not a failed read
			}
			rec.ReadAt = coverTextNow().UTC()
			if rerr != nil {
				rec.Status, rec.Error = covertext.StatusError, rerr.Error()
				note(func() {
					readFailed++
					if len(failures) < 10 {
						failures = append(failures, fmt.Sprintf("%s (%s %s): %v", b.ID, ci.ref.Source, ci.ref.Hash[:12], rerr))
					}
				})
			} else {
				rec.Status, rec.Text, rec.Raw, rec.Model, rec.EndpointID = covertext.StatusOK, res.Text, res.Raw, res.Model, res.EndpointID
				note(func() { readOK++ })
			}
			if err := covertext.Put(kv, rec); err != nil {
				return fmt.Errorf("store cover text %s: %w", ci.ref.Hash, err)
			}
		}
		return nil
	})

	mu.Lock()
	defer mu.Unlock()
	mode := "READ"
	if dryRun {
		mode = "DRY RUN"
	}
	env.Log(slog.LevelInfo, fmt.Sprintf(
		"%s — cover text over %d books: books_with_covers=%d distinct_images=%d already_current=%d to_read=%d read_ok=%d read_failed=%d gather_errors=%d index_write_errors=%d workers=%d",
		mode, len(books), booksWithImages, images, current, toRead, readOK, readFailed, gatherErrs, indexWriteErr, workers))
	sort.Strings(failures)
	for _, f := range failures {
		env.Log(slog.LevelWarn, "  failed: "+f)
	}
	if runErr == nil && dryRun {
		env.summary(fmt.Sprintf("%d cover images would be read", toRead))
	} else if runErr == nil {
		env.summary(coverTextRunSummary(readOK, readFailed))
	}
	return runErr
}

func coverOpsRunSummary(applied, errors int) string {
	return fmt.Sprintf("%d folder covers applied, %d errors", applied, errors)
}

func coverTextRunSummary(read, failed int) string {
	return fmt.Sprintf("%d cover images read, %d failed", read, failed)
}
