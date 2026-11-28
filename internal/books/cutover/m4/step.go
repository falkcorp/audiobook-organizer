// file: internal/books/cutover/m4/step.go
// version: 1.6.0
// guid: a9d5f13e-7c02-4b68-8e41-35b0c6d7e2f8
// last-edited: 2026-11-18

// Package m4 is books' cutover step M4, Tasks (03 §3.8 row M4; 05-tasks
// §5T.8.3; F5-16): HEAD's operation families into core's task store through
// tasks.Importer, each run's rows imported in one batch with their source rows
// deleted, the HEAD def IDs mapped to task kinds by internal/books/cutover/
// kindrename.
//
// The step is dark until F5-18 registers it: nothing here is reached from
// internal/books/cutover's step list or from main. It takes the Importer, the
// legacy reader and HEAD's reconcile as parameters, and neither imports
// internal/books/store (a cutover step is a leaf: layering) nor
// internal/books/cutover (which imports this package once the step list exists),
// so the step ID comes in as a parameter too.
package m4

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/falkcorp/mediacore/startprogress"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/datamigrate"
	"github.com/falkcorp/mediacore/tasks"
)

// Outcomes the step counts beside the runner's "quarantined".
const (
	OutcomeRun         = "run-imported"         // a run and every row it owned, imported and deleted
	OutcomeDerived     = "derived-dropped"      // an index, definition or census row, deleted by rule
	OutcomeDeferred    = "dependent-deferred"   // a run-owned row visited before its run's driver; the driver pulls it
	OutcomeOrphan      = "orphan-quarantined"   // a run-owned row of no run record
	OutcomeRunQuarRows = "run-rows-quarantined" // the rows of a quarantined run, quarantined with it
	// OutcomeItemSuperseded counts item outcomes carried whole as a checkpoint
	// because another outcome of the same item won the item page.
	OutcomeItemSuperseded = "item-outcome-superseded"
	// OutcomeCandidateResultsCarried counts the per-book result rows of a
	// candidate-fetch run staged under books' metadata_candidate_result: family,
	// one per row, in the chunk that imports the run and deletes the op_result:
	// rows.
	OutcomeCandidateResultsCarried = "candidate-results-carried"

	// OutcomeCandidateResultsQuarantined counts the per-book result rows of a
	// candidate-fetch run that do not decode as a result: each is quarantined
	// with its bytes instead of carried, so nothing undecodable enters the
	// family. The rehearsal reads this count by name.
	OutcomeCandidateResultsQuarantined = "candidate-results-quarantined"

	// OutcomeV1CandidateFetchQuarantined counts the v1 operations of HEAD's real
	// candidate-fetch type (headV1CandidateFetchType) that the step quarantined,
	// with their op_result: rows: one per operation. The rehearsal reads this
	// number to decide what to do about them (ruling 4(d)); the step itself
	// carries none of them.
	OutcomeV1CandidateFetchQuarantined = "v1-candidate-fetch-quarantined"

	// OutcomeV1CandidateFetchResultsQuarantined counts the op_result: rows of
	// those same operations: one per row, driver and every other kind of row
	// (log lines, summary, checkpoint journal) excluded. It pairs with
	// OutcomeV1CandidateFetchQuarantined as n_rows to n_ops, and the rehearsal
	// reads both by name against the census of the prod copy. Each row is also
	// counted once in the generic quarantined outcome, which this one overlays.
	// Like every outcome it is the count of this boot's chunks: a boot that
	// resumed after a crash reports only the runs it stepped.
	OutcomeV1CandidateFetchResultsQuarantined = "v1-candidate-fetch-results-quarantined"
)

// Config is what the step needs besides its declaration.
type Config struct {
	// Importer is the native task store's importer (module.Importers' tasks
	// member): tasks.NativeImporter over c/tasks/.
	Importer tasks.Importer
	// Legacy is books' legacy range: where Step reads the rows a run owns. The
	// runner binds it after the store is open, so it is a function.
	Legacy func() storage.Reader
	// Reconcile is HEAD's ReconcileOpsV3WithV2 (internal/books/store), the
	// every-boot repair that makes every v3 record agree with its v2 row. The
	// step runs it once, before it decodes anything (5T.8.3 order step 1). It is
	// a parameter because this package cannot import the store.
	Reconcile func(ctx context.Context) error
	// ScanStandDownKey is the stand-down key of the converted scan kinds
	// (books.library.scan and books.library.scan-full share it, 5T.8.2): the
	// key the imported stand-down marker holds. The step cannot name it: it is
	// the books tasks registration's (F5-18 and the books kinds' row), not a
	// value this step may invent.
	ScanStandDownKey tasks.Key
	// Location is the zone the scheduler's maintenance window dates were
	// written in (HEAD wrote the local calendar day, time.Local): the window
	// clock is that date's midnight in this zone. Required, not defaulted, so a
	// build can never silently read the date as UTC.
	Location *time.Location
	// StampAt is the time every imported Requires stamp carries. HEAD stored the
	// dependency revision a completion was recorded at, never the time, so the
	// stamp has no source time; a fixed instant (the migration's, chosen once by
	// the caller) keeps a resumed boot's stamps equal to an uninterrupted one's.
	StampAt time.Time
	// Logger receives one line per quarantined run (its ID and a fixed class,
	// never a value). nil discards.
	Logger *slog.Logger
}

// Migration is the step's state: the importer and the step's own accounting. It
// holds no per-run state: the runner steps its shards concurrently, so every
// Step call is independent.
type Migration struct {
	imp    tasks.Importer
	legacy func() storage.Reader
	recon  func(ctx context.Context) error
	logger *slog.Logger

	scanKey tasks.Key
	loc     *time.Location
	stampAt time.Time

	reconMu   sync.Mutex
	reconDone bool

	runs, runsQuarantined, rowsQuarantined, derived, deferred, orphans atomic.Int64
	clocks, markers, buckets, stamps, dropped                          atomic.Int64
}

// New returns the data migration for the step with ID id.
//
// raisesLevel and after are the flip's: F3's books level and the StepRefs of
// the steps that must run first (books' level step), the same two M2, M3 and M5
// take.
//
// Parallelism is CPU(): the work is decoding and one batch per chunk, and the
// partition is disjoint by construction. A run's rows are written by exactly
// one worker, the one that steps the run's driver row (opv3:run:<id>, or
// operation:<id> for a v1 operation with no v3 record; see driverOf): the
// driver reads every row the run owns, imports them and stages their deletes in
// its own chunk's batch. Another worker that reaches one of those rows first
// finds the run's record still present and leaves the row alone (the driver
// pulls it), or, when the runner already recorded the driver's write of it in
// this boot, never steps it at all (RewritesInPlace: a write into another
// shard's unvisited part is recorded and skipped). A run's driver commits the
// import and every delete of the run together, so once the record is absent its
// rows are absent too; a row that is still present with no run record is an
// orphan that nothing else will ever claim (a row handed over just before its
// driver's commit is told apart by re-reading the row itself). Two workers therefore never write one row, and no run
// is imported twice (the importer's create-only guard would refuse it).
func New(cfg Config, id string, raisesLevel int, after []storage.StepRef) (datamigrate.DataMigration, error) {
	switch {
	case cfg.Importer == nil:
		return datamigrate.DataMigration{}, errors.New("m4: Config.Importer is required")
	case cfg.Legacy == nil:
		return datamigrate.DataMigration{}, errors.New("m4: Config.Legacy is books' legacy range")
	case cfg.Reconcile == nil:
		return datamigrate.DataMigration{}, errors.New("m4: Config.Reconcile is HEAD's ReconcileOpsV3WithV2 (5T.8.3 order step 1)")
	case cfg.ScanStandDownKey == "":
		return datamigrate.DataMigration{}, errors.New("m4: Config.ScanStandDownKey is the scan kinds' stand-down key")
	case cfg.StampAt.IsZero():
		return datamigrate.DataMigration{}, errors.New("m4: Config.StampAt is the time the imported Requires stamps carry")
	case cfg.Location == nil:
		return datamigrate.DataMigration{}, errors.New("m4: Config.Location is the zone HEAD wrote the maintenance window's date in")
	case id == "":
		return datamigrate.DataMigration{}, errors.New("m4: the step ID is required")
	case raisesLevel <= 0:
		return datamigrate.DataMigration{}, errors.New("m4: raisesLevel is the flip's books level, above 0")
	case len(after) == 0:
		return datamigrate.DataMigration{}, errors.New("m4: after is books' level step")
	}
	m := &Migration{imp: cfg.Importer, legacy: cfg.Legacy, recon: cfg.Reconcile, logger: cfg.Logger, scanKey: cfg.ScanStandDownKey, loc: cfg.Location, stampAt: cfg.StampAt.UTC()}
	if m.logger == nil {
		m.logger = slog.New(slog.DiscardHandler)
	}
	return datamigrate.DataMigration{
		ID:          id,
		Owner:       "books",
		Description: "the operation families (runs, trails, rows, marks) into core's task store",
		Source:      SourceRanges(),
		Parallelism: tasks.CPU(),
		Mode:        datamigrate.BootBlocking,
		Compat:      storage.Breaking,
		RaisesLevel: raisesLevel,
		After:       append([]storage.StepRef(nil), after...),
		Cutover:     true,
		// A run's driver writes (deletes) rows in other shards' unvisited key
		// ranges: see New.
		RewritesInPlace: true,
		Step:            m.Step,
		Verify:          m.Verify,
	}, nil
}

// StepIDs are the IDs of M4's two steps. They are the caller's: F3-06 reserved
// M4's step ID in internal/books/cutover/stepids.go, and a later flip adds
// the activity rewrite's beside it.
type StepIDs struct {
	// Runs is the step that imports the operation families into core's task
	// store.
	Runs string
	// Activity is the in-place rewrite of the activity feed's kind references.
	Activity string
}

// Steps returns M4's two steps in the order they run: the run families' step
// after the passed refs, then the activity rewrite after the passed refs and
// the run families' step (each later step runs After the one before it, so the
// feed names kinds only once the runs that carry them have been imported).
// Both raise raisesLevel, which is the flip's. It is the one constructor F5-18
// calls; New and NewActivity build the steps one by one for tests.
func Steps(cfg Config, actCfg ActivityConfig, ids StepIDs, raisesLevel int, after []storage.StepRef) ([]datamigrate.DataMigration, error) {
	if ids.Runs == ids.Activity {
		return nil, fmt.Errorf("m4: the two steps need different IDs, both are %q", ids.Runs)
	}
	runs, err := New(cfg, ids.Runs, raisesLevel, after)
	if err != nil {
		return nil, err
	}
	actAfter := append(append([]storage.StepRef(nil), after...), storage.StepRef{Owner: storage.Owner(runs.Owner), DataMigration: runs.ID})
	act, err := NewActivity(actCfg, ids.Activity, raisesLevel, actAfter)
	if err != nil {
		return nil, err
	}
	return []datamigrate.DataMigration{runs, act}, nil
}

// reconcile runs HEAD's reconcile once, before the first row is decoded. A
// failure fails every Step: the boot stops with the checkpoint open.
func (m *Migration) reconcile(ctx context.Context) error {
	m.reconMu.Lock()
	defer m.reconMu.Unlock()
	if m.reconDone {
		return nil
	}
	if err := m.recon(ctx); err != nil {
		return fmt.Errorf("m4: reconcile the v3 records with their v2 rows: %w", err)
	}
	m.reconDone = true
	return nil
}

// Step handles one source row.
func (m *Migration) Step(ctx context.Context, kv storage.KV, w *datamigrate.StepWriter) error {
	if err := m.reconcile(ctx); err != nil {
		return err
	}
	key := string(kv.Key)
	family, id, ok := familyOf(key)
	switch {
	case !ok:
		return fmt.Errorf("m4: the row %q is outside the step's source", key)
	case isDerived(family):
		m.derived.Add(1)
		w.Count(OutcomeDerived)
		return w.Delete(kv.Key)
	case family == prefixRun:
		return m.stepRun(ctx, kv, w, id)
	case family == prefixSched || family == settingTick || family == keyFullSweep || family == keyWindow:
		return m.stepClock(ctx, kv, w)
	case family == keyPause:
		return m.stepPause(ctx, kv, w)
	case family == keyStandDown:
		return m.stepStandDown(ctx, kv, w)
	case family == prefixBatch:
		return m.stepBucket(ctx, kv, w)
	case family == prefixCompletion:
		return m.stepSubjectStamps(ctx, kv, w)
	case family == prefixDeprev:
		return m.stepDeprev(ctx, kv, w)
	}
	// A row a run owns, visited before (or without) its run's driver.
	driver, err := m.driverOf(ctx, id)
	if err != nil {
		return err
	}
	if family == prefixOp1 && driver == driverOp1 {
		return m.stepRun(ctx, kv, w, id)
	}
	switch driver {
	case driverRun, driverOp1:
		m.deferred.Add(1)
		w.Count(OutcomeDeferred)
		return nil // the run's driver pulls it
	}
	// No driver now. Either the row is an orphan, or its driver's chunk
	// committed after the runner handed this row over and took it with the run
	// (the runner iterates a snapshot): that is told apart by the row's own
	// key, which the driver's batch deleted.
	if _, gone := m.legacy().Get(ctx, kv.Key); errors.Is(gone, storage.ErrNotFound) {
		m.deferred.Add(1)
		w.Count(OutcomeDeferred)
		return nil
	} else if gone != nil {
		return gone
	}
	m.logger.Warn("m4: a run-owned row of no run record is quarantined", "key", key)
	m.orphans.Add(1)
	return w.Quarantine(kv.Key, kv.Value, reasonOrphan)
}

// The row that drives a run's import.
const (
	driverNone = iota
	driverRun  // opv3:run:<id>
	driverOp1  // operation:<id>, for a v1 operation no v3 record covers
)

// driverOf says which row decides the fate of every row of run id: its v3
// record, or, with no v3 record, the v1 operation row. Nothing else.
//
// The step's shards run in parallel and commit in no fixed order, so the
// answer must not hang on a row that another shard's worker can move in the
// meantime. Every row it reads is one that only the run's own driver ever
// writes: the v3 record, and the v1 operation row, which another worker
// either defers to (it is the driver) or, when the run has a v3 record,
// leaves alone. A row an orphan path can quarantine on its own, such as the
// v2 operation row, never takes part: it once did (a v2 operation row of no
// v3 record made the v1 row an orphan), and then a v1 operation was imported
// or set aside depending on which shard committed first. A v2 operation row
// beside a v1 operation with no v3 record is now the v1 driver's to read,
// and convertV1 sets the whole operation aside for it. A v2 operation row
// with neither is an orphan, quarantined when visited.
func (m *Migration) driverOf(ctx context.Context, id string) (int, error) {
	r := m.legacy()
	for _, c := range []struct {
		key  string
		want int
	}{{prefixRun + id, driverRun}, {prefixOp1 + id, driverOp1}} {
		_, err := r.Get(ctx, []byte(c.key))
		switch {
		case err == nil:
			return c.want, nil
		case !errors.Is(err, storage.ErrNotFound):
			return driverNone, err
		}
	}
	return driverNone, nil
}

// stepRun imports one run: the run record, then every row the run owns, in one
// batch, with the deletes of exactly those rows.
func (m *Migration) stepRun(ctx context.Context, kv storage.KV, w *datamigrate.StepWriter, id string) error {
	// The runner's kv comes from the iterator's snapshot, which can predate the
	// reconcile that ran in this boot's first Step: read the record itself.
	raw, err := m.legacy().Get(ctx, kv.Key)
	switch {
	case errors.Is(err, storage.ErrNotFound):
		return nil // gone since the snapshot: its rows are orphans, set aside when visited
	case err != nil:
		return err
	}
	rr, err := m.collect(ctx, id, storage.KV{Key: kv.Key, Value: raw})
	if err != nil {
		return err
	}
	c, reason := convert(rr)
	if reason != "" {
		return m.quarantineRun(rr, w, reason)
	}
	b := w.Batch()
	if err := m.imp.Run(ctx, b, c.rec); err != nil {
		return fmt.Errorf("m4: import run %q: %w", id, err)
	}
	if err := m.imp.RunData(ctx, b, c.rec.ID, c.data); err != nil {
		return fmt.Errorf("m4: import the data of run %q: %w", id, err)
	}
	if c.superseded > 0 {
		// Counted as an outcome of its own, once per outcome carried, so the report
		// says how many items had two outcomes.
		for range c.superseded {
			w.Count(OutcomeItemSuperseded)
		}
		m.logger.Info("m4: item outcomes carried as superseded", "run", id, "count", c.superseded)
	}
	// A result row that does not decode is quarantined by the carry (it is the
	// quarantine that removes its source key), so the delete loop skips it.
	bad, err := carryCandidates(w, c)
	if err != nil {
		return err
	}
	m.rowsQuarantined.Add(int64(len(bad)))
	for _, row := range rr.all() {
		if bad[string(row.Key)] {
			continue
		}
		if strings.HasPrefix(string(row.Key), prefixOpState1) && strings.HasSuffix(string(row.Key), ":params") {
			// The chunk journal of a running backfill is live state (HEAD's
			// keyfamilies.go says so) that nothing here consumes: set aside
			// rather than deleted, until the owner rules on it.
			m.logger.Warn("m4: a v1 checkpoint journal row is quarantined", "run", rr.id)
			m.rowsQuarantined.Add(1)
			if err := w.Quarantine(row.Key, row.Value, reasonV1Params); err != nil {
				return err
			}
			continue
		}
		if rr.op2 != nil && string(row.Key) == string(rr.op2.Key) && !json.Valid(row.Value) {
			// The v2 operation row is a mirror of the record just imported, but
			// bytes that are not even JSON are not deleted unseen: set aside.
			m.logger.Warn("m4: a run's v2 operation row is quarantined", "run", rr.id)
			m.rowsQuarantined.Add(1)
			if err := w.Quarantine(row.Key, row.Value, reasonOpV2); err != nil {
				return err
			}
			continue
		}
		if err := w.Delete(row.Key); err != nil {
			return err
		}
	}
	m.runs.Add(1)
	w.Count(OutcomeRun)
	return nil
}

// carryCandidates stages the per-book result rows of a candidate-fetch run
// under books' metadata_candidate_result: family, in the chunk that imports the
// run and deletes the op_result: rows, before the deletes. Each is a plain Set
// of a key nothing else writes in this step (one row per run and book), so a
// re-run of the chunk after a crash rewrites the same bytes (m3/guestpolicy.go's
// shape).
//
// A row that does not decode as a result is not carried: only that row (not the
// run) is quarantined, bytes kept, and counted by name. The run stays imported
// because its other rows are good candidates and the run's own history is
// intact; the quarantine record keeps what a reader would otherwise have to
// refuse. The returned set holds the source keys it quarantined, which removes
// them, so the caller must not delete them again.
func carryCandidates(w *datamigrate.StepWriter, c *converted) (quarantined map[string]bool, err error) {
	for _, cr := range c.candidates {
		var shape candidateRowShape
		if json.Unmarshal(cr.raw, &shape) != nil {
			if err := w.Quarantine([]byte(cr.source), cr.raw, reasonCandidateRow); err != nil {
				return nil, fmt.Errorf("m4: quarantine the candidate result %q: %w", cr.source, err)
			}
			w.Count(OutcomeCandidateResultsQuarantined)
			if quarantined == nil {
				quarantined = map[string]bool{}
			}
			quarantined[cr.source] = true
			continue
		}
		if err := w.Set([]byte(cr.key), cr.raw); err != nil {
			return nil, fmt.Errorf("m4: carry the candidate result %q: %w", cr.key, err)
		}
		w.Count(OutcomeCandidateResultsCarried)
	}
	return quarantined, nil
}

// quarantineRun sets the run record and everything the run owns aside, with the
// reason class, so none of it is left to read as an orphan.
func (m *Migration) quarantineRun(rr *runRows, w *datamigrate.StepWriter, reason string) error {
	m.logger.Warn("m4: a run is quarantined", "run", rr.id, "reason", reason)
	v1cf := isHeadV1CandidateFetch(rr)
	resultPrefix := prefixOpRes1 + rr.id + ":"
	for _, row := range rr.all() {
		driver := string(row.Key) == prefixRun+rr.id || (rr.run == nil && string(row.Key) == prefixOp1+rr.id)
		why := reasonOfRunQuar
		if driver {
			why = reason
		}
		if err := w.Quarantine(row.Key, row.Value, why); err != nil {
			return err
		}
		if driver {
			m.runsQuarantined.Add(1)
		} else {
			m.rowsQuarantined.Add(1)
		}
		// One count per op_result: row, counted with its own Quarantine so the
		// chunk that sets it aside is the chunk that counts it.
		if v1cf && strings.HasPrefix(string(row.Key), resultPrefix) {
			w.Count(OutcomeV1CandidateFetchResultsQuarantined)
		}
	}
	if v1cf {
		w.Count(OutcomeV1CandidateFetchQuarantined)
	}
	return nil
}

// headV1CandidateFetchType is the Type HEAD's v1 operation row carries for a
// candidate-fetch run (internal/metabatch/fetch_ops_index.go candidateFetchOpType,
// a7a7a53d9). It is not a spelling kindrename knows, so such a run is
// quarantined with reasonKind and its op_result: rows go with it.
const headV1CandidateFetchType = "metadata_candidate_fetch"

// isHeadV1CandidateFetch reports whether rr is a v1 operation (no v3 record) of
// HEAD's candidate-fetch type, whatever the reason it was quarantined for.
func isHeadV1CandidateFetch(rr *runRows) bool {
	if rr.run != nil || rr.op1 == nil {
		return false
	}
	var op op1Row
	return json.Unmarshal(rr.op1.Value, &op) == nil && op.Type == headV1CandidateFetchType
}

// collect reads every row HEAD stores for run id, cloned. run is the driver row
// the step was handed.
func (m *Migration) collect(ctx context.Context, id string, run storage.KV) (*runRows, error) {
	r := m.legacy()
	rr := &runRows{id: id}
	if strings.HasPrefix(string(run.Key), prefixOp1) {
		rr.op1 = &run // a v1 operation with no v3 record: its row drives the import
	} else {
		rr.run = &run
	}
	one := func(prefix string) (*storage.KV, error) {
		raw, err := r.Get(ctx, []byte(prefix+id))
		switch {
		case errors.Is(err, storage.ErrNotFound):
			return nil, nil
		case err != nil:
			return nil, err
		}
		return &storage.KV{Key: []byte(prefix + id), Value: raw}, nil
	}
	var err error
	if rr.prog, err = one(prefixProg); err != nil {
		return nil, err
	}
	if rr.ckpt, err = one(prefixCkpt); err != nil {
		return nil, err
	}
	if rr.ledger, err = one(prefixLedger); err != nil {
		return nil, err
	}
	if rr.op2, err = one(prefixOp2); err != nil {
		return nil, err
	}
	if rr.state2, err = one(prefixState2); err != nil {
		return nil, err
	}
	if rr.op1 == nil {
		if rr.op1, err = one(prefixOp1); err != nil {
			return nil, err
		}
	}
	if rr.sum1, err = one(prefixOpSum1); err != nil {
		return nil, err
	}
	if rr.state1, err = one(prefixOpState1); err != nil {
		return nil, err
	}
	for _, f := range []struct {
		prefix string
		dst    *[]storage.KV
	}{
		{prefixEvt, &rr.evt}, {prefixIntent, &rr.intent}, {prefixItem, &rr.item}, {prefixLog, &rr.log},
		{prefixSnap, &rr.snap}, {prefixMark, &rr.mark}, {prefixRowMark, &rr.rowmark},
		{prefixRow, &rr.row}, {prefixRowIx, &rr.rowix}, {prefixLog2, &rr.log2}, {prefixErr2, &rr.err2},
		{prefixOpLog1, &rr.log1}, {prefixOpRes1, &rr.res1}, {prefixOpState1, &rr.jrnl1},
	} {
		if *f.dst, err = scanRows(ctx, r, f.prefix+id+":"); err != nil {
			return nil, err
		}
	}
	return rr, nil
}

// scanRows reads every row under prefix through r, cloned.
func scanRows(ctx context.Context, r storage.Reader, prefix string) ([]storage.KV, error) {
	var out []storage.KV
	for kv, err := range r.Scan(ctx, storage.ScanOptions{Start: []byte(prefix), End: prefixEnd(prefix)}) {
		if err != nil {
			return nil, err
		}
		out = append(out, kv.Clone())
	}
	return out, nil
}

// Verify is the step's invariant gate: no row of any source family is left, and
// this boot's accounting is reported. The counts are this boot's: a boot that
// resumed after a crash reports only what it stepped.
func (m *Migration) Verify(ctx context.Context, r storage.Reader) (datamigrate.VerifyReport, error) {
	rep := datamigrate.VerifyReport{
		Read:        m.runs.Load() + m.runsQuarantined.Load() + m.clocks.Load() + m.markers.Load() + m.buckets.Load() + m.stamps.Load() + m.dropped.Load(),
		Written:     m.runs.Load() + m.clocks.Load() + m.markers.Load() + m.buckets.Load() + m.stamps.Load(),
		Quarantined: m.runsQuarantined.Load() + m.rowsQuarantined.Load() + m.orphans.Load(),
	}
	for _, rg := range SourceRanges() {
		// One probe per family is enough: any key in the range is a row the
		// step missed. Each probe is one progress unit: a seek over the
		// tombstones the step just left can itself be long.
		startprogress.Report(ctx)
		it, err := r.NewIterator(ctx, storage.ScanOptions{Start: rg.Start, End: rg.End, KeysOnly: true})
		if err != nil {
			return rep, err
		}
		if it.First() {
			rep.Failures = append(rep.Failures, fmt.Sprintf("a row of %s is still present (%s)", strings.TrimSuffix(string(rg.Start), ":"), it.Key()))
		}
		if err := errors.Join(it.Err(), it.Close()); err != nil {
			return rep, err
		}
	}
	return rep, nil
}
