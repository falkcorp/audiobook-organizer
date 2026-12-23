// file: internal/maintenance/jobs/kinds.go
// guid: a3972df8-a6a8-49ee-b157-c35c462e3c8d

package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/falkcorp/audiobook-organizer/pkg/ops"

	"github.com/falkcorp/audiobook-organizer/internal/books/runrecords"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskmanage"
	"github.com/falkcorp/audiobook-organizer/internal/maintenance"
	"github.com/falkcorp/audiobook-organizer/internal/operations"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
)

// Native books Task kinds for the maintenance jobs (F5-01, 05-tasks 5T.8.2 group
// T2). One shell serves every job: each job's existing Run(ctx, store,
// reporter, dryRun) is the shared body, HEAD's wrapper
// (internal/server/maintenance_job_op.go) is its v2 shell and Kinds below is
// its native one. The kinds are DARK: nothing registers them before the tasks
// flip (F5-18), which also deletes internal/maintenance.
//
// Every job body reaches its stores only through the Store its shell hands it
// (05-tasks conversion rule 3): the native shell hands deps.NewStore(rc.Writer()).

// The groups below are maintenance.JobStore's, copied one for one: Store is
// built from them, one embedded interface per group, because interfacebloat
// counts declared entries and a flat list would be one 100-entry finding.
// The two compile-time assertions after Store keep the method sets equal.

type storeBookReader interface {
	storeBookLookup
	storeBookRelatedReader
}

type storeBookLookup interface {
	GetBookByID(id string) (*database.Book, error)
	GetAllBooksCore(limit, offset int) ([]database.BookCore, error)
	GetAllBooksFullFrom(afterID string, limit int) ([]database.Book, error)
	ListBookIDs() ([]string, error)
}

type storeBookRelatedReader interface {
	GetBooksBySeriesIDCore(seriesID int) ([]database.BookCore, error)
	GetBooksBySeriesIDAllVersions(seriesID int) ([]database.BookCore, error)
	GetBookChangeHistory(bookID string, limit int) ([]database.MetadataChangeRecord, error)
	GetBooksByVersionGroup(groupID string) ([]database.Book, error)
}

type storeBookWriter interface {
	UpdateBook(id string, book *database.Book) (*database.Book, error)
	ModifyBook(id string, fn func(*database.Book) error) (*database.Book, error)
	DeleteBook(id string) error
	RecomputeBookAggregates(bookID string) error
	PruneBookSnapshots(id string, keepCount int) (int, error)
}

type storeManualOnlyReader interface {
	GetSeriesByID(id int) (*database.Series, error)
	GetBookAuthors(bookID string) ([]database.BookAuthor, error)
	GetBookTagsDetailed(bookID string) ([]database.BookTag, error)
}

type storeBookStore interface {
	storeBookReader
	storeBookWriter
	storeManualOnlyReader
	database.MetadataFieldStateReader
}

type storeBookFileReader interface {
	GetBookFiles(bookID string) ([]database.BookFile, error)
	GetBookFileByID(bookID, fileID string) (*database.BookFile, error)
	GetBookFileByPath(filePath string) (*database.BookFile, error)
	BookFilesAtPath(path string) ([]database.BookFile, error)
	GetAllBookFilesCore() ([]database.BookFileCore, error)
	GetBookFilesNeedingDelugeImportCore() ([]database.BookFileCore, error)
}

type storeBookFileWriter interface {
	CreateBookFile(file *database.BookFile) error
	BatchCreateBookFiles(files []*database.BookFile) error
	UpdateBookFile(id string, file *database.BookFile) error
	MoveBookFilesToBook(fileIDs []string, sourceBookID, targetBookID string) error
	SetBookFileHash(id, hash string) error
	ModifyBookFile(bookID, fileID string, fn func(*database.BookFile) error) (*database.BookFile, error)
}

type storeBookFileStore interface {
	storeBookFileReader
	storeBookFileWriter
}

type storeContributorStore interface {
	CreateAuthor(name string) (*database.Author, error)
	GetAllAuthors() ([]database.Author, error)
	GetAuthorByID(id int) (*database.Author, error)
	GetAuthorByName(name string) (*database.Author, error)
	ModifyBookAuthors(bookID string, fn func([]database.BookAuthor) ([]database.BookAuthor, error)) ([]database.BookAuthor, error)
	GetAllSeries() ([]database.Series, error)
	GetAllSeriesBookCounts() (map[int]int, error)
}

type storeUserStateStore interface {
	ListUsers() ([]database.User, error)
	GetUserBookState(userID, bookID string) (*database.UserBookState, error)
	SetUserBookState(state *database.UserBookState) error
	SetUserPosition(userID, bookID, segmentID string, positionSeconds float64) error
	ListUserPositionsForBook(userID, bookID string) ([]database.UserPosition, error)
	AddBookUserTag(bookID string, tag string) error
	GetBookUserTags(bookID string) ([]string, error)
}

type storeOperationRecordStore interface {
	GetOperationByID(id string) (*database.Operation, error)
	GetOperationV2(id string) (*database.OperationV2Row, error)
	database.ReviewDecisionReader
	GetOperationResults(operationID string) ([]database.OperationResult, error)
	CreateOperationResult(result *database.OperationResult) error
	ListOperations(limit, offset int) ([]database.Operation, int, error)
	DeleteOperationWithLogs(id string) error
}

type storeOperationStateStore interface {
	GetOperationState(opID string) ([]byte, error)
	SaveOperationState(opID string, state []byte) error
	DeleteOperationState(opID string) error
}

type storeUndoLedgerStore interface {
	GetBookChanges(bookID string) ([]*database.OperationChange, error)
	CreateOperationChange(change *database.OperationChange) error
}

type storeOperationStore interface {
	storeOperationRecordStore
	storeOperationStateStore
	storeUndoLedgerStore
}

type storeKVStore interface {
	GetSetting(key string) (*database.Setting, error)
	SetSetting(key, value, typ string) error
	database.RawKVStore
}

type storeExternalIDStore interface {
	GetExternalIDsForBook(bookID string) ([]database.ExternalIDMapping, error)
	ReassignExternalIDs(oldBookID, newBookID string) error
}

// Store is the narrow interface the converted jobs call (plan section (l) item
// 4): the method set of maintenance.JobStore, declared here so F5-18 can delete
// internal/maintenance.
//
// Several jobs also reach for a wider capability by a runtime assertion on this
// value (database.AsSyncIdentityStore, database.AsBookmarkStore, dedup.Store,
// fileops.BookFileHashRecorder and the others named in
// docs/agent-tasks/platform-core/seams.d/F5-01.md). What deps.NewStore returns
// must satisfy each of them, or that job refuses or silently skips.
type Store interface {
	storeBookStore
	storeBookFileStore
	storeContributorStore
	storeUserStateStore
	storeOperationStore
	storeKVStore
	storeExternalIDStore
	database.ChapterReader
}

var (
	_ Store                = maintenance.JobStore(nil)
	_ maintenance.JobStore = Store(nil)
)

// KindDeps is what the owner (books, from F5-18) declares for the kinds (rule
// R10; 05-tasks 5T.8.4 store-capture).
type KindDeps struct {
	Client func() tasks.Client
	// NewStore returns the job's store view for one run: its write methods go
	// through w (F5-18: internal/books/writer over rc.Writer()), its read
	// methods to the books store. w is nil for a ReadOnly kind (core hands a
	// ReadOnly run no writer), and such a job writes nothing. A nil NewStore, or
	// a nil Store from it, fails the run before the job starts.
	NewStore func(w tasks.Writer) Store

	// writes derives every job's declared write set; nil means jobWritesFor,
	// the derivation from the traces and the shared table. It is a field, not a
	// package variable a test swaps, so a test that makes the derivation fail
	// (KindsWithFailingWrites) cannot be seen by another test building the
	// kinds beside it under t.Parallel. Unexported: only this package's tests
	// set it, and F5-18 leaves it nil.
	writes writesDeriver
}

const (
	// kindNamePrefix is rule R3: tasks.Kind("books." + <HEAD def ID>), and the
	// HEAD def ID is "maintenance." + the job ID.
	kindNamePrefix = "books.maintenance."

	// signalMemDB is the readiness component the kinds wait for (rule R5,
	// NoWarmupWait false, which every maintenance def is). Books registers the
	// component with the health registry at F5-18.
	signalMemDB tasks.ReadySignal = "books.memdb"
)

// Kinds returns one native kind per registered maintenance job, in
// maintenance.All() order. Nothing registers them in production: F5-18 passes
// the list to Registrar.Tasks. sched is the schedule lookup of rule R9; nil
// means no kind is scheduled. The error is a job whose declared write set cannot
// be derived (a trace names a store method the shared table has no row for): no
// kind is returned then, because a list that silently lacks one job's writes
// would register it as declaring none.
func Kinds(deps KindDeps, sched func(tasks.Kind) *tasks.Schedule) ([]tasks.Definition, error) {
	jobs := maintenance.All()
	out := make([]tasks.Definition, 0, len(jobs))
	for _, job := range jobs {
		d, err := kindFor(job, deps, sched)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, nil
}

// kindsRoot is Kinds as the one-result list function tasklint's
// unregistered-kind rule recognises (it counts a package-level func whose only
// result is []tasks.Definition; Kinds also returns an error, so it is not one),
// named from non-test code so the rule counts it a registration root until
// F5-18's Registrar.Tasks call replaces this line (a list function nothing
// references registers nothing, and the analyzer does not load test files).
// Nothing calls it: it exists for the analyzer, and the error it drops is
// Kinds' to report to its real caller. F5-18 deletes both lines.
func kindsRoot(deps KindDeps, sched func(tasks.Kind) *tasks.Schedule) []tasks.Definition {
	defs, err := Kinds(deps, sched)
	if err != nil {
		return nil
	}
	return defs
}

var _ = kindsRoot

// kindFor builds one job's native kind.
func kindFor(job maintenance.MaintenanceJob, deps KindDeps, sched func(tasks.Kind) *tasks.Schedule) (tasks.Definition, error) {
	id := job.ID()
	writes := deps.writes
	if writes == nil {
		writes = jobWritesFor
	}
	fx, err := effectsFor(writes, id)
	if err != nil {
		return nil, fmt.Errorf("maintenance job %s: %w", id, err)
	}
	kind := tasks.Kind(kindNamePrefix + id)
	pol := job.Policy()

	c := tasks.Common{
		Title:    job.Name(),
		Help:     job.Description(),
		Effects:  fx,
		Perms:    tasks.Permissions{Start: startRequirement(job), Manage: taskmanage.Requirement()},
		Resume:   resumeForJob(id, pol.ResumePolicy),
		Priority: tasks.PriorityNormal,
		Timeout:  pol.Timeout,
		Ready:    []tasks.ReadySignal{signalMemDB},
	}
	if pol.ConcurrencyKey != "" {
		c.ConcurrencyKey = tasks.Key("books." + pol.ConcurrencyKey)
	}
	taskkit.SetSchedule(&c, kind, sched)
	shell := kindShell{kind: kind, job: job, deps: deps, liveOnly: !AdvertisedDryRunDefault(job), derivesApply: declaresApplyKey(job)}
	return tasks.Task(kind, tasks.TaskSpec[json.RawMessage, json.RawMessage]{Common: c, Run: shell.run}), nil
}

// resumeFor is rule R5's resume column. An unspecified policy stays zero, which
// registration refuses.
func resumeFor(p opsregistry.ResumePolicy) tasks.ResumePolicy {
	switch p {
	case opsregistry.ResumeRestart:
		return tasks.ResumeContinue
	case opsregistry.ResumeRequeue:
		return tasks.ResumeFromZero
	case opsregistry.ResumeDrop:
		return tasks.ResumeDrop
	case opsregistry.ResumeAsk:
		return tasks.ResumeAsk
	}
	return 0
}

// checkpointingJobs are the jobs whose Run restores a checkpoint through
// operations.LoadCheckpoint (backfill-file-hashes and recompute-book-aggregates).
// TestJobKinds_ResumeContinueMeansCheckpoint derives the set from the code and
// fails when this one drifts.
var checkpointingJobs = map[string]bool{
	"backfill-file-hashes":      true,
	"recompute-book-aggregates": true,
}

// resumeForJob is resumeFor, except that HEAD's ResumeRestart on a job that
// never checkpoints becomes ResumeFromZero. At HEAD such a run is re-entered
// from the top with nothing to restore (the watchdog even strikes it as
// "uncheckpointed"); ResumeContinue says "restore a checkpoint", which these
// five (bulk-deluge-import, cleanup-empty-folders, refetch-missing-authors,
// retention-and-hygiene, scan-composer-tags) never write, so the kind says what
// the run does: the same RunID, from zero. 05-tasks 5T.3.6.
func resumeForJob(id string, p opsregistry.ResumePolicy) tasks.ResumePolicy {
	r := resumeFor(p)
	if r == tasks.ResumeContinue && !checkpointingJobs[id] {
		return tasks.ResumeFromZero
	}
	return r
}

// settingsManageScopes is the route requirement of HEAD's settings.manage atom
// (05-rbac 6.1, internal/books.AtomTable). internal/books imports this package
// through its import graph, so the table cannot be read from here; the
// external test TestJobKinds_StartRequirementMatchesAtomTable fails when the two
// drift.
var settingsManageScopes = []rbac.Permission{
	"core:settings.manage", "books:settings.manage", "core:tasks.manage", "core:system.view",
	"core:system.manage", "core:library.manage", "core:library.browse", "core:integrations.manage",
}

// startRequirement is rule R6: the job's PermissionAware atom, else
// settings.manage (the HEAD wrapper's rule). A permission other than
// settings.manage has no row here, so it yields the zero requirement and the
// kind is refused at registration (fail closed) rather than starting on a
// guessed scope.
func startRequirement(job maintenance.MaintenanceJob) rbac.Requirement {
	atom := "settings.manage"
	if pa, ok := job.(maintenance.PermissionAware); ok && pa.Permission() != "" {
		atom = pa.Permission()
	}
	if atom == "settings.manage" {
		return rbac.AllOf(settingsManageScopes...)
	}
	return rbac.Requirement{}
}

// effectsFor is rule R7's "Writes found": per job, the resource kinds its body
// and every function it calls write (jobWritesFor). They are DERIVED, not typed:
// kinds_writes.go lists, per job, the store write methods the job reaches, and
// the union of their rows in the shared table
// (internal/maintenance/resources) is the set. An empty set is a job that
// writes nothing (ReadOnly). A job missing from the traces gets no declared
// Effects, which registration refuses. The error is a trace that names a method
// the table has no row for.
//
// writes is the derivation of the per-job sets (jobWritesFor, unless a test
// passes another).
//
// Resource kinds (tasks.Res("books", kind)) are the pkg/ops constants.
func effectsFor(writes writesDeriver, jobID string) (tasks.Effects, error) {
	all, err := writes()
	if err != nil {
		return tasks.Effects{}, err
	}
	ws, ok := all[jobID]
	if !ok {
		return tasks.Effects{}, nil
	}
	if len(ws) == 0 {
		return tasks.ReadOnly(), nil
	}
	refs := make([]tasks.Resource, len(ws))
	for i, w := range ws {
		refs[i] = tasks.Res("books", string(w))
	}
	fx := tasks.Writes(refs...)
	switch jobID {
	case "backfill-book-files",
		"backfill-file-hashes",
		"backfill-metadata-source-hash",
		"bulk-deluge-import",
		"cleanup-series",
		"dedup-books",
		"enrich-book-files",
		"fix-author-narrator-swap",
		"fix-read-by-narrator",
		"fix-version-groups",
		"merge-chapter-groups",
		"normalize-primary-flags",
		"prune-book-snapshots",
		"purge-unknown-author-duplicates",
		"recompute-book-aggregates",
		"refetch-missing-authors",
		"relink-missing-to-itunes",
		"repoint-version-primary",
		"revert-metadata-fetch",
		"scan-composer-tags":
		// The book's lock covers its book row and the rows keyed by it that a
		// book write stages in the same batch (its metadata_cache stamp and
		// its ident: rows, internal/booklock), so those are per item too when
		// the job writes them.
		per := []tasks.Resource{tasks.Res("books", string(ops.ResBooks))}
		for _, r := range []ops.Resource{ops.ResMetadataCache, ops.ResIndexes} {
			if slices.Contains(ws, r) {
				per = append(per, tasks.Res("books", string(r)))
			}
		}
		fx = fx.PerItem(per...)
	}
	if reason, ok := wholeKindReasons[jobID]; ok {
		fx = fx.WholeKind(reason)
	}
	if previewReadsJobs[jobID] {
		fx = fx.PreviewReads()
	}
	return fx, nil
}

// previewReadsJobs is the jobs whose dry run is measured to write nothing
// (internal/plugins/maintenance, TestMaintenancePreviews_WriteNothing), so a
// Preview run of one claims no writes (Effects.PreviewReads). A job joins only
// with a measured case there. None of them has a ConcurrencyKey, so none needs
// a PreviewKey.
var previewReadsJobs = map[string]bool{
	"cleanup-series":            true,
	"fix-author-narrator-swap":  true,
	"fix-read-by-narrator":      true,
	"fix-version-groups":        true,
	"normalize-primary-flags":   true,
	"recompute-book-aggregates": true,
	"repoint-version-primary":   true,
}

// wholeKindReasons is the jobs that hold their books writes for the whole run
// instead of declaring PerItem(books), with why.
var wholeKindReasons = map[string]string{
	// retention-and-hygiene deletes the dead book:series: and book:author: key
	// prefixes once and prunes old operations; it writes no live book row.
	"retention-and-hygiene": "deletes dead book-prefix keys once and old operations; writes no live book row",
}

// kindShell is the native shell around one job's Run.
type kindShell struct {
	kind tasks.Kind
	job  maintenance.MaintenanceJob
	deps KindDeps
	// liveOnly is HEAD's "no preview": a job that advertises no dry-run default
	// declares no Preview at HEAD, and keeps refusing a preview here (rule R7,
	// "Live-only writer").
	liveOnly bool
	// derivesApply is a job whose params declare an "apply" switch beside
	// dry_run (repoint-version-primary). Native, a run's mode is the one switch:
	// the shell sets apply from it and refuses an apply key in params, so a live
	// run cannot be a silent preview (HEAD's two-switch rule stays in its own
	// wrapper until F5-18 deletes it).
	derivesApply bool
}

// run is the native TaskSpec.Run of every maintenance kind (05-tasks 5T.8.2).
func (k kindShell) run(rc *tasks.RC, raw json.RawMessage) (json.RawMessage, error) {
	if k.liveOnly && rc.Mode() != tasks.ModeLive {
		return nil, fmt.Errorf("%s: preview not supported; start with mode live", k.kind)
	}
	live := rc.Mode() == tasks.ModeLive
	modeKeys := []string{"dry_run", "dryRun"}
	if k.derivesApply {
		modeKeys = append(modeKeys, "apply")
	}
	if err := refuseModeKeys(k.kind, raw, modeKeys...); err != nil {
		return nil, err
	}
	if k.derivesApply {
		var err error
		if raw, err = setParamBool(k.kind, raw, "apply", live); err != nil {
			return nil, err
		}
	}
	// HEAD's dispatcher calls a job's ParamsValidator before it queues a run.
	// core has no start-time hook for it, so the shell calls it before the job
	// touches a store: a bad request fails the run first thing, with the same
	// error the dispatcher would have answered.
	if pv, ok := k.job.(maintenance.ParamsValidator); ok {
		if err := pv.ValidateParams(raw, !live); err != nil {
			return nil, err
		}
	}
	if k.deps.NewStore == nil {
		return nil, fmt.Errorf("%s: KindDeps.NewStore is not set", k.kind)
	}
	store := k.deps.NewStore(rc.Writer())
	if store == nil {
		return nil, fmt.Errorf("%s: KindDeps.NewStore returned no store", k.kind)
	}

	var res resultBox
	var client tasks.Client
	if k.deps.Client != nil {
		client = k.deps.Client()
	}
	ctx := runrecords.WithRun(rc.Context(), rc, client)
	ctx = maintenance.WithOperationID(ctx, string(rc.RunID()))
	ctx = maintenance.WithRawParams(ctx, raw)
	ctx = maintenance.WithResultSetter(ctx, res.set)
	ctx = operations.WithCheckpoints(ctx, jobCheckpoints{rc})

	// The write direction is never the default: only an explicit live mode
	// writes (a requeue or resume reaches here with the mode the run was
	// started with, never Go's zero value).
	dryRun := !live
	runErr := k.job.Run(ctx, store, newRCProgress(rc), dryRun)

	out, merr := res.marshal()
	if merr != nil {
		return nil, errors.Join(fmt.Errorf("%s: encode result: %w", k.kind, merr), runErr)
	}
	if limit, ok := rc.ResultLimit(); ok && out != nil {
		size := len(out)
		if runErr != nil {
			size += len(runErr.Error())
		}
		if size > limit {
			return nil, errors.Join(fmt.Errorf("%s: result and error need %d bytes, run limit is %d", k.kind, size, limit), runErr)
		}
	}
	if runErr != nil && out != nil {
		// HEAD stores a failed run's result on its row (merge-chapter-groups
		// persists a cancelled merge's outcomes and journal IDs on purpose),
		// and core keeps the non-zero result of a Run that returns an error
		// on the failed record too (F5-18d, O5). The log records only that a
		// result was kept and its size: the payload is the job's own data
		// (paths, titles, counts) and can be megabytes, so it is neither copied
		// into the log nor truncated into it.
		rc.Log().Warn("run failed; its partial result is kept on the failed record", "kind", string(k.kind), "result_bytes", len(out))
	}
	if errors.Is(runErr, maintenance.ErrContinueInPlace) {
		// The job's "restart this same run" is core's ErrContinueInPlace.
		runErr = fmt.Errorf("%w: %w", tasks.ErrContinueInPlace, runErr)
	}
	return out, runErr
}

// refuseModeKeys is 05-tasks 5T.3.7 mode contract item 1: a dry_run or dryRun
// key in params is refused (the start route answers 400 first; this is the
// backstop), and so is any other key the shell derives from the mode (keys).
// Keys are compared case-insensitively because the jobs decode their params
// with encoding/json, which matches field names that way. Empty and null
// params are fine: a requeue starts with none.
func refuseModeKeys(kind tasks.Kind, raw json.RawMessage, keys ...string) error {
	m, err := paramObject(kind, raw)
	if err != nil {
		return err
	}
	for key := range m {
		for _, banned := range keys {
			if strings.EqualFold(key, banned) {
				return fmt.Errorf("%s: params carry %q; the run's mode comes from the start request, not params", kind, key)
			}
		}
	}
	return nil
}

// paramObject decodes params as a JSON object; empty and null params are an
// empty object.
func paramObject(kind tasks.Kind, raw json.RawMessage) (map[string]json.RawMessage, error) {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || bytes.Equal(t, []byte("null")) {
		return nil, nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(t, &m); err != nil {
		return nil, fmt.Errorf("%s: decode params: %w", kind, err)
	}
	return m, nil
}

// setParamBool returns params with key set to v.
func setParamBool(kind tasks.Kind, raw json.RawMessage, key string, v bool) (json.RawMessage, error) {
	m, err := paramObject(kind, raw)
	if err != nil {
		return nil, err
	}
	if m == nil {
		m = map[string]json.RawMessage{}
	}
	m[key] = json.RawMessage(strconv.FormatBool(v))
	return json.Marshal(m)
}

// declaresApplyKey reports whether the job's Policy().Params names an "apply"
// switch (repoint-version-primary's second mode key).
func declaresApplyKey(job maintenance.MaintenanceJob) bool {
	t := reflect.TypeOf(job.Policy().Params)
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == nil || t.Kind() != reflect.Struct {
		return false
	}
	for field := range t.Fields() {
		if name, _, _ := strings.Cut(field.Tag.Get("json"), ","); name == "apply" {
			return true
		}
	}
	return false
}

// Direct job callers may have no run record. The native shell always
// supplies a setter, and any failure from that setter must reach the caller.
func setJobSummary(ctx context.Context, summary any) error {
	err := maintenance.SetResult(ctx, summary)
	if errors.Is(err, maintenance.ErrNoResultSetter) {
		return nil
	}
	return err
}

// resultBox captures the value a job passes to maintenance.SetResult.
type resultBox struct {
	mu  sync.Mutex
	has bool
	v   any
}

func (b *resultBox) set(v any) error {
	b.mu.Lock()
	b.has, b.v = true, v
	b.mu.Unlock()
	return nil
}

// marshal returns the captured result, or nil (JSON null) when the job set none.
func (b *resultBox) marshal() (json.RawMessage, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.has {
		return nil, nil
	}
	return json.Marshal(b.v)
}

// Older native maintenance runs stored OperationState in the unnamed slot.
// Other kinds use that slot for unrelated parameters, so only jobs bridge it.
type jobCheckpoints struct{ *tasks.RC }

func (c jobCheckpoints) RestoreAs(name string, v any) (bool, error) {
	found, err := c.RC.RestoreAs(name, v)
	if err != nil || found || name != "books.state" {
		return found, err
	}
	return c.Restore(v)
}

// rcProgress is the native maintenance.ProgressReporter (and ProgressSeeder)
// over rc.Progress()/rc.Log(). Jobs report from their own worker pools, so the
// counters and the report that carries them sit under one mutex: a report never
// carries a count older than one already sent.
type rcProgress struct {
	rc    *tasks.RC
	mu    sync.Mutex
	done  int64
	total int64
}

var (
	_ maintenance.ProgressReporter = (*rcProgress)(nil)
	_ maintenance.ProgressSeeder   = (*rcProgress)(nil)
)

func newRCProgress(rc *tasks.RC) *rcProgress { return &rcProgress{rc: rc} }

func (p *rcProgress) SetTotal(n int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.total = int64(n)
	p.reportLocked()
}

func (p *rcProgress) Increment() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.done++
	p.reportLocked()
}

// SeedProgress moves the count to done for a job that resumes by skipping rows
// the earlier attempt finished.
func (p *rcProgress) SeedProgress(done int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.done = int64(done)
	p.reportLocked()
}

func (p *rcProgress) reportLocked() {
	total := tasks.Unknown()
	if p.total > 0 {
		total = tasks.Known(p.total)
	}
	p.rc.Progress().Set(p.done, total)
}

// Log writes the job's line to the run's logger at the level it names (an
// unknown level logs at info) and does not stamp liveness, as at HEAD.
func (p *rcProgress) Log(level, message string, details *string) {
	lvl := slog.LevelInfo
	switch strings.ToLower(level) {
	case "debug":
		lvl = slog.LevelDebug
	case "warn", "warning":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	}
	if details != nil {
		p.rc.Log().Log(p.rc.Context(), lvl, message, "details", *details)
		return
	}
	p.rc.Log().Log(p.rc.Context(), lvl, message)
}
