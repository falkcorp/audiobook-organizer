// file: internal/books/sidecutover/step.go
// guid: 6a2e9d41-73c5-4b18-9f06-d4e1b7a35c28

// Package sidecutover is books' side-records step (TASK-08i;
// docs/plans/2026-12-side-records-to-core.md section 3): the per-run families
// books kept beside core's run records after the tasks flip, moved into core's
// run store and retired.
//
//   - taskresult:<run>:<book> becomes a core row of the same run (ID the book,
//     Class the status, Data the stored JSON, filed under the book). A status
//     of applied or rejected also writes the review decision (candreview:).
//     A row whose run is gone is deleted. A row core already holds wins.
//   - taskstate:<run>[:params] of an open run becomes the named checkpoint
//     books.state (books.state.params). A terminal or missing run's state is
//     deleted. A checkpoint core already holds wins. The metadata-upgrade
//     cursor (taskstate:metabatch:metadata-upgrade-cursor) moves to its own
//     key when that key is unset.
//   - tasksummary:<run> is deleted (decision D3: never read).
//
// Finish then turns the v1 results M4 imported as head-v1-result:<name>
// checkpoints into rows by the same rule the run-record reader applied to
// them, deletes those checkpoints, and rebuilds core's rows-by-subject index,
// which may only happen behind this step's level.
//
// Like the R2 cutover steps it is a leaf: it imports neither internal/books
// nor internal/books/store, so the row and subject shapes are restated here
// and pinned to theirs by tests.
package sidecutover

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/startprogress"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/datamigrate"
	"github.com/falkcorp/mediacore/tasks"
)

// Source families, the checkpoint names they become, and the keys beside them.
const (
	ResultPrefix  = "taskresult:"
	StatePrefix   = "taskstate:"
	SummaryPrefix = "tasksummary:"

	// StateCheckpoint and ParamsCheckpoint are internal/operations/state.go's
	// names for a run's state and its chunk journal.
	StateCheckpoint  = "books.state"
	ParamsCheckpoint = "books.state.params"

	// V1ResultPrefix names the checkpoints M4 imported v1 per-book results
	// under: head-v1-result:<book id or file path>.
	V1ResultPrefix = "head-v1-result:"

	// ReviewPrefix is the review-decision family (TASK-08c):
	// candreview:<run>:<book>.
	ReviewPrefix = "candreview:"

	// UpgradeCursorKey is the metadata-upgrade sweep's own key (TASK-08g), and
	// legacyCursorRun/legacyCursorSuffix the taskstate: key it came from.
	UpgradeCursorKey   = "metaupgrade:cursor"
	legacyCursorRun    = "metabatch"
	legacyCursorSuffix = "metadata-upgrade-cursor"
)

// Outcomes the step counts beside the runner's "quarantined".
const (
	OutcomeResultConverted = "result-converted"  // a taskresult: row became a core row
	OutcomeResultKept      = "result-core-kept"  // core already held the row: the source is deleted
	OutcomeResultOrphan    = "result-orphan"     // the run is gone: the row is deleted
	OutcomeDecision        = "decision-written"  // an applied/rejected status written to candreview:
	OutcomeStateConverted  = "state-converted"   // an open run's state became a named checkpoint
	OutcomeStateKept       = "state-core-kept"   // core already held the checkpoint
	OutcomeStateDropped    = "state-dropped"     // the run is terminal or gone
	OutcomeCursorMoved     = "cursor-moved"      // the upgrade cursor moved to its own key
	OutcomeCursorDropped   = "cursor-superseded" // its own key was already set
	OutcomeSummaryDropped  = "summary-dropped"   // D3
	// OutcomeEstimated counts a row the read-only estimate
	// (`storage migrate --estimate`) cannot place: it has no batch, so it
	// cannot read core's run store. The full dry run migrates a copy and
	// counts the outcomes above exactly.
	OutcomeEstimated = "estimated"
)

// BookSubject is internal/books/runrecords.BookSubject: the subject a per-book
// result row is filed under (pinned by TestBookSubjectMatchesRunRecords).
func BookSubject(id string) entity.Ref { return entity.Ref{Module: "books", Kind: "books", ID: id} }

// result is the fields of internal/books/store.OperationResult the step reads.
// The row's Data is the stored bytes, never a re-encoding.
type result struct {
	OperationID string    `json:"operation_id"`
	BookID      string    `json:"book_id"`
	Status      string    `json:"status"`
	CreatedAt   time.Time `json:"created_at"`
}

// decision is internal/books/store.ReviewDecision.
type decision struct {
	Status string    `json:"status"`
	At     time.Time `json:"at"`
	Actor  string    `json:"actor"`
}

// Importer is what the step needs of core's task importer: the Importer
// itself (RunData), reading a run back, and the checkpoint-to-row capability.
// The kernel's bound importer (module.Importers.Tasks) is all three.
type Importer interface {
	tasks.Importer
	tasks.ImportedRunReader
	tasks.CheckpointRowImporter
}

// Config is what the step needs besides its declaration.
type Config struct {
	// Tasks is module.Importers.Tasks. It must also be an Importer (the step
	// type-asserts when it runs, since the kernel binds it late).
	Tasks tasks.Importer
	// Logger receives counts and one line per run Finish converts. nil discards.
	Logger *slog.Logger
	// FinishBatchBytes bounds one Finish batch (0: 4 MiB), FinishBatchItems
	// its checkpoints (0: 2,000), FinishWorkers its parallel runs (0: CPUs).
	FinishBatchBytes int
	FinishBatchItems int
	FinishWorkers    int
}

// Migration is the step's state: the importer and the accounting. It holds no
// per-row state: shards are stepped concurrently.
type Migration struct {
	cfg Config
	log *slog.Logger

	read, written, dropped atomic.Int64

	// Finish's counts, logged and asserted by tests.
	V1Runs, V1Converted, V1Kept, V1Invalid, V1Oversize, V1Decisions atomic.Int64
}

// SourceRanges are the step's Source: the three retired families.
func SourceRanges() []storage.Range {
	out := make([]storage.Range, 0, 3)
	for _, p := range []string{ResultPrefix, StatePrefix, SummaryPrefix} {
		out = append(out, storage.Range{Start: []byte(p), End: prefixEnd(p)})
	}
	return out
}

func prefixEnd(p string) []byte {
	b := []byte(p)
	b[len(b)-1]++
	return b
}

// New returns the step with ID id, run behind books' level step at
// raisesLevel (after names it).
//
// Parallelism is CPU(): each source row's fate depends only on that row, its
// run record (read, never written) and keys no other row writes (its own core
// row or checkpoint, its own review decision), so shards are disjoint by
// construction. Finish partitions by run.
func New(cfg Config, id string, raisesLevel int, after []storage.StepRef) (datamigrate.DataMigration, *Migration, error) {
	switch {
	case cfg.Tasks == nil:
		return datamigrate.DataMigration{}, nil, errors.New("sidecutover: Config.Tasks is required")
	case id == "":
		return datamigrate.DataMigration{}, nil, errors.New("sidecutover: the step ID is required")
	case raisesLevel <= 0:
		return datamigrate.DataMigration{}, nil, errors.New("sidecutover: raisesLevel is books' side-records level")
	case len(after) == 0:
		return datamigrate.DataMigration{}, nil, errors.New("sidecutover: after is books' level step")
	}
	m := &Migration{cfg: cfg, log: cfg.Logger}
	if m.log == nil {
		m.log = slog.New(slog.DiscardHandler)
	}
	return datamigrate.DataMigration{
		ID:          id,
		Owner:       "books",
		Description: "books' per-run side records (taskresult:, taskstate:, tasksummary:, imported v1 results) into core run rows and checkpoints",
		Source:      SourceRanges(),
		Parallelism: tasks.CPU(),
		Mode:        datamigrate.BootBlocking,
		Compat:      storage.Breaking,
		RaisesLevel: raisesLevel,
		After:       append([]storage.StepRef(nil), after...),
		Cutover:     true,
		Step:        m.Step,
		Finish:      m.Finish,
		Verify:      m.Verify,
	}, m, nil
}

func (m *Migration) importer() (Importer, error) {
	imp, ok := m.cfg.Tasks.(Importer)
	if !ok {
		return nil, errors.New("sidecutover: the task importer cannot read runs back or convert checkpoints")
	}
	return imp, nil
}

// Step implements datamigrate.DataMigration.Step for one source row.
func (m *Migration) Step(ctx context.Context, kv storage.KV, w *datamigrate.StepWriter) error {
	m.read.Add(1)
	key := string(kv.Key)
	if w.Batch() == nil {
		w.Count(OutcomeEstimated)
		return w.Delete(kv.Key)
	}
	switch {
	case strings.HasPrefix(key, ResultPrefix):
		return m.stepResult(ctx, kv, w)
	case strings.HasPrefix(key, StatePrefix):
		return m.stepState(ctx, kv, w)
	case strings.HasPrefix(key, SummaryPrefix):
		return m.drop(w, kv.Key, OutcomeSummaryDropped)
	}
	return m.quarantine(w, kv, "not a side-record key")
}

func (m *Migration) drop(w *datamigrate.StepWriter, key []byte, outcome string) error {
	if err := w.Delete(key); err != nil {
		return err
	}
	m.dropped.Add(1)
	w.Count(outcome)
	return nil
}

func (m *Migration) converted(w *datamigrate.StepWriter, key []byte, outcome string) error {
	if err := w.Delete(key); err != nil {
		return err
	}
	m.written.Add(1)
	w.Count(outcome)
	return nil
}

func (m *Migration) quarantine(w *datamigrate.StepWriter, kv storage.KV, reason string) error {
	if err := w.Quarantine(kv.Key, kv.Value, reason); err != nil {
		return err
	}
	m.dropped.Add(1)
	return nil
}

// run reads run id as the chunk sees it: found false when it is gone.
func (m *Migration) run(ctx context.Context, imp Importer, b *storage.Batch, id string) (tasks.RunRecord, bool, error) {
	if id == "" {
		return tasks.RunRecord{}, false, nil
	}
	rec, found, err := imp.ImportedRun(ctx, b, tasks.RunID(id))
	if errors.Is(err, tasks.ErrRunMalformed) {
		return tasks.RunRecord{}, false, nil // served by no reader: its records go with it
	}
	return rec, found, err
}

func (m *Migration) stepResult(ctx context.Context, kv storage.KV, w *datamigrate.StepWriter) error {
	imp, err := m.importer()
	if err != nil {
		return err
	}
	rest := strings.TrimPrefix(string(kv.Key), ResultPrefix)
	runID, book, ok := strings.Cut(rest, ":")
	var r result
	switch {
	case !ok || runID == "" || book == "":
		return m.quarantine(w, kv, "taskresult key is not <run>:<book>")
	case json.Unmarshal(kv.Value, &r) != nil:
		return m.quarantine(w, kv, "taskresult value does not decode")
	case r.OperationID != runID || r.BookID != book:
		return m.quarantine(w, kv, "taskresult value names another run or book than its key")
	case len(kv.Value) > tasks.MaxRowDataBytes:
		return m.quarantine(w, kv, "taskresult value is over core's row data limit")
	}
	b := w.Batch()
	rec, found, err := m.run(ctx, imp, b, runID)
	if err != nil {
		return err
	}
	if !found {
		return m.drop(w, kv.Key, OutcomeResultOrphan)
	}
	if err := m.decide(ctx, b, w, runID, r); err != nil {
		return err
	}
	seen, err := imp.ImportedRow(ctx, b, rec.ID, book)
	if err != nil {
		return err
	}
	if seen {
		return m.converted(w, kv.Key, OutcomeResultKept)
	}
	row := tasks.Row{ID: book, Class: r.Status, Subjects: []entity.Ref{BookSubject(book)}, Data: bytes.Clone(kv.Value)}
	if err := imp.RunData(ctx, b, rec.ID, tasks.RunData{Rows: []tasks.Row{row}}); err != nil {
		return err
	}
	return m.converted(w, kv.Key, OutcomeResultConverted)
}

// decide writes an applied or rejected status into the review family (D1),
// unless a decision is already recorded: a later review wins over the
// status the fetch row carried.
func (m *Migration) decide(ctx context.Context, b *storage.Batch, w *datamigrate.StepWriter, runID string, r result) error {
	if r.Status != "applied" && r.Status != "rejected" {
		return nil
	}
	ok, err := writeDecision(ctx, b, runID, r)
	if err != nil || !ok {
		return err
	}
	w.Count(OutcomeDecision)
	return nil
}

// writeDecision stages candreview:<run>:<book> through b's origin (books'
// legacy range) when it is unset. ok reports a write.
func writeDecision(ctx context.Context, b *storage.Batch, runID string, r result) (bool, error) {
	key := []byte(ReviewPrefix + runID + ":" + r.BookID)
	switch _, err := b.Get(ctx, key); {
	case err == nil:
		return false, nil
	case !errors.Is(err, storage.ErrNotFound):
		return false, err
	}
	raw, err := json.Marshal(decision{Status: r.Status, At: r.CreatedAt})
	if err != nil {
		return false, err
	}
	return true, b.Set(key, raw)
}

func (m *Migration) stepState(ctx context.Context, kv storage.KV, w *datamigrate.StepWriter) error {
	imp, err := m.importer()
	if err != nil {
		return err
	}
	rest := strings.TrimPrefix(string(kv.Key), StatePrefix)
	runID, suffix, _ := strings.Cut(rest, ":")
	b := w.Batch()
	if runID == legacyCursorRun && suffix == legacyCursorSuffix {
		switch _, err := b.Get(ctx, []byte(UpgradeCursorKey)); {
		case err == nil:
			return m.drop(w, kv.Key, OutcomeCursorDropped)
		case !errors.Is(err, storage.ErrNotFound):
			return err
		}
		if err := b.Set([]byte(UpgradeCursorKey), bytes.Clone(kv.Value)); err != nil {
			return err
		}
		return m.converted(w, kv.Key, OutcomeCursorMoved)
	}
	var name string
	switch suffix {
	case "":
		name = StateCheckpoint
	case "params":
		name = ParamsCheckpoint
	default:
		return m.quarantine(w, kv, "taskstate key is not <run> or <run>:params")
	}
	rec, found, err := m.run(ctx, imp, b, runID)
	if err != nil {
		return err
	}
	if !found || rec.State.Terminal() {
		return m.drop(w, kv.Key, OutcomeStateDropped)
	}
	if _, have, err := imp.ImportedCheckpoint(ctx, b, rec.ID, name); err != nil {
		return err
	} else if have {
		return m.converted(w, kv.Key, OutcomeStateKept)
	}
	if err := imp.RunData(ctx, b, rec.ID, tasks.RunData{Checkpoints: map[string][]byte{name: bytes.Clone(kv.Value)}}); err != nil {
		return err
	}
	return m.converted(w, kv.Key, OutcomeStateConverted)
}

// Finish converts the imported v1 result checkpoints into rows, then rebuilds
// the rows-by-subject index. Both are idempotent: a converted checkpoint is
// deleted in the batch that writes its row, so a second call finds only what
// the first did not commit, and the rebuild starts again from nothing.
func (m *Migration) Finish(ctx context.Context, db *storage.DB) error {
	imp, err := m.importer()
	if err != nil {
		return err
	}
	legacy, ok := db.Legacy("books")
	if !ok {
		return errors.New("sidecutover: the store has no books legacy range")
	}
	runs, err := imp.CheckpointRuns(ctx, V1ResultPrefix)
	if err != nil {
		return err
	}
	workers := m.cfg.FinishWorkers
	if workers <= 0 {
		workers = runtime.NumCPU()
	}
	// Runs are disjoint: each worker writes only its run's rows, checkpoints
	// and review decisions.
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(workers)
	for _, id := range runs {
		g.Go(func() error { return m.convertV1Run(gctx, imp, legacy, id) })
	}
	if err := g.Wait(); err != nil {
		return err
	}
	m.log.Info("sidecutover: v1 results converted", "runs", m.V1Runs.Load(), "rows", m.V1Converted.Load(),
		"core_kept", m.V1Kept.Load(), "invalid", m.V1Invalid.Load(), "oversize", m.V1Oversize.Load(), "decisions", m.V1Decisions.Load())
	return imp.RebuildSubjectIndex(ctx)
}

// convertV1Run converts one run's v1 checkpoints, one bounded batch at a time.
// Each batch reads the next page from the start of the prefix: what earlier
// batches converted is deleted, so the page is always the unconverted rest.
func (m *Migration) convertV1Run(ctx context.Context, imp Importer, legacy storage.LegacyRange, id tasks.RunID) error {
	maxBytes, maxItems := m.cfg.FinishBatchBytes, m.cfg.FinishBatchItems
	if maxBytes <= 0 {
		maxBytes = 4 << 20
	}
	if maxItems <= 0 {
		maxItems = 2000
	}
	m.V1Runs.Add(1)
	for {
		var page []tasks.NamedCheckpoint
		size := 0
		for cp, err := range imp.ImportedCheckpoints(ctx, id, V1ResultPrefix) {
			if err != nil {
				return err
			}
			page = append(page, cp)
			size += len(cp.Data)
			if len(page) >= maxItems || size >= maxBytes {
				break
			}
		}
		if len(page) == 0 {
			return nil
		}
		if err := m.convertV1Page(ctx, imp, legacy, id, page); err != nil {
			return fmt.Errorf("sidecutover: v1 results of run %s: %w", id, err)
		}
		// One committed page is one unit of boot progress: on prod's 2.5 M
		// checkpoints Finish runs ~17 min, far past one start extension.
		startprogress.Report(ctx)
	}
}

func (m *Migration) convertV1Page(ctx context.Context, imp Importer, legacy storage.LegacyRange, id tasks.RunID, page []tasks.NamedCheckpoint) (err error) {
	b := legacy.NewIndexedBatch()
	defer func() { err = errors.Join(err, b.Close()) }()
	rec, found, err := imp.ImportedRun(ctx, b, id)
	if err != nil && !errors.Is(err, tasks.ErrRunMalformed) {
		return err
	}
	var rows []tasks.Row
	staged := map[string]bool{}
	for _, cp := range page {
		if err := imp.DeleteCheckpoint(ctx, b, id, cp.Name); err != nil {
			return err
		}
		if !found {
			m.V1Invalid.Add(1)
			continue
		}
		// The run-record reader's rule for imported v1 history: a value that
		// is not a result of this run (some kinds keyed by file path) was
		// never shown, so it is dropped, not converted.
		var r result
		if json.Unmarshal(cp.Data, &r) != nil || r.BookID == "" || r.OperationID != string(id) {
			m.V1Invalid.Add(1)
			continue
		}
		if len(cp.Data) > tasks.MaxRowDataBytes {
			m.V1Oversize.Add(1)
			m.log.Warn("sidecutover: v1 result over core's row data limit dropped", "run", string(id), "bytes", len(cp.Data))
			continue
		}
		if staged[r.BookID] {
			m.V1Kept.Add(1) // the reader kept the first of a book's results
			continue
		}
		if have, err := imp.ImportedRow(ctx, b, id, r.BookID); err != nil {
			return err
		} else if have {
			m.V1Kept.Add(1)
			continue
		}
		staged[r.BookID] = true
		if r.Status == "applied" || r.Status == "rejected" {
			wrote, err := writeDecision(ctx, b, string(id), r)
			if err != nil {
				return err
			}
			if wrote {
				m.V1Decisions.Add(1)
			}
		}
		rows = append(rows, tasks.Row{ID: r.BookID, Class: r.Status, Subjects: []entity.Ref{BookSubject(r.BookID)}, Data: bytes.Clone(cp.Data)})
	}
	if len(rows) > 0 {
		if err := imp.RunData(ctx, b, rec.ID, tasks.RunData{Rows: rows}); err != nil {
			return err
		}
		m.V1Converted.Add(int64(len(rows)))
	}
	return b.Commit(ctx, storage.Sync)
}

// Verify checks that every source family is empty and reports the step's
// counts in source rows (read = written + dropped, quarantined included).
func (m *Migration) Verify(ctx context.Context, r storage.Reader) (datamigrate.VerifyReport, error) {
	rep := datamigrate.VerifyReport{Read: m.read.Load(), Written: m.written.Load()}
	for _, rg := range SourceRanges() {
		n := 0
		for _, err := range r.Scan(ctx, storage.ScanOptions{Start: rg.Start, End: rg.End, KeysOnly: true}) {
			if err != nil {
				return rep, err
			}
			n++
		}
		if n > 0 {
			rep.Failures = append(rep.Failures, fmt.Sprintf("%d rows left under %s", n, rg.Start))
		}
	}
	return rep, nil
}
