// file: internal/books/store/ops_reconcile_cutover.go
// version: 0.2.0
// guid: b3e7a5d2-91c4-4f68-a0d3-5c8e2f1b7a49
// last-edited: 2026-12-07

package store

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/falkcorp/mediacore/startprogress"
	"github.com/falkcorp/mediacore/storage"

	"github.com/falkcorp/audiobook-organizer/internal/operations/state"
)

// OpsV3Projection is what HEAD's ReconcileOpsV3WithV2 would write over books'
// legacy range, kept in memory: the tasks cutover step (M4; 05-tasks 5T.8.3
// order step 1) reads the runs through it, so every v3 record it decodes
// agrees with its v2 row, without writing the legacy keyspace.
//
// The step cannot let the reconcile write. By the time M4 runs, the build's
// claims over the ops families are retired, and a retired claim refuses a Set
// (storage.ClaimRetired). A store whose records are all current (HEAD repairs
// every record at every boot, so a store HEAD last booted cleanly) projects
// nothing; one HEAD's last boot could not repair, or one a binary without the
// opv3 projection wrote after it, projects the repairs here.
type OpsV3Projection struct {
	// Rows are the opv3: rows the reconcile would set, by key: the rebuilt
	// run and progress records, the migrate event, the checkpoint carrying the
	// opv2 state bytes and a filled successor. Index and census keys are left
	// out: the cutover drops those families by rule.
	Rows map[string][]byte
	// Hidden are the key ranges (End exclusive) the reconcile would delete: an
	// orphan run's opv3 keys, and a rebuilt run's snapshot pages, ledger and
	// marks when the rebuild ends it. A key in Rows is never hidden.
	Hidden []storage.Range
}

// Empty reports whether the projection changes nothing.
func (p *OpsV3Projection) Empty() bool {
	return p == nil || (len(p.Rows) == 0 && len(p.Hidden) == 0)
}

// ProjectOpsV3ForCutover is ReconcileOpsV3WithV2 over books' legacy range r
// with its writes kept in memory (OpsV3Projection). It reads only: the same
// detection pass, then, for every stale run, the same record migration 065
// derives (migratedRunRecord, the migrate event, the legacy checkpoint copy and
// the successor fill), and for every orphan the same delete.
//
// It takes no lock: the cutover runs before any writer of the ops families
// exists. The store is the migration-step kind (no memdb warmup, never closed:
// it owns nothing), as the legacy steps' are.
func ProjectOpsV3ForCutover(ctx context.Context, r storage.LegacyRange) (*OpsV3Projection, OpsV3ReconcileReport, error) {
	s, err := newStepStore(r)
	if err != nil {
		return nil, OpsV3ReconcileReport{}, err
	}
	return s.projectOpsV3(ctx, time.Now().UTC())
}

func (p *PebbleStore) projectOpsV3(ctx context.Context, now time.Time) (*OpsV3Projection, OpsV3ReconcileReport, error) {
	var rep OpsV3ReconcileReport
	start := time.Now()
	stale, checked, err := p.findStaleRunsV3(ctx)
	if err != nil {
		return nil, rep, err
	}
	rep.Checked, rep.Stale = checked, len(stale)
	orphans, err := p.findOrphanRunsV3(ctx)
	if err != nil {
		return nil, rep, err
	}

	col := newOpsV3Collect()
	st := p.newOpsV3Stage(col)
	built := map[string]*RunRecord{} // the projected record of each rebuilt run
	var requeued []string
	for i, id := range stale {
		if i%opsV3MigrationBatch == 0 {
			if err := ctx.Err(); err != nil {
				return nil, rep, err
			}
			startprogress.Report(ctx)
		}
		row, raw, gerr := p.getOpV2Raw(id)
		if gerr != nil {
			if !errors.Is(gerr, errOpsV3Undecodable) {
				return nil, rep, gerr
			}
			rep.Undecodable++
			opsV3Log.Warn("opv3 cutover projection: opv2 row %s does not decode; not migrated: %v", id, gerr)
			continue
		}
		if row == nil {
			continue
		}
		hash := opsV3RowHash(raw)
		cur, err := p.loadRunV3(id)
		if err != nil {
			if !errors.Is(err, errOpsV3Undecodable) {
				return nil, rep, err
			}
			rep.Undecodable++
			opsV3Log.Warn("opv3 cutover projection: run record %s does not decode; left alone: %v", id, err)
			continue
		}
		if cur != nil && cur.V2RowHash == hash {
			rep.Current++
			continue
		}
		rec, why, ok := migratedRunRecord(cur, row, hash)
		from := state.V3("")
		if cur != nil {
			from = cur.State
		}
		reason := why
		if why == "" && !ok {
			reason = "v2 status " + row.Status
		}
		tr := &Transition{From: from, To: rec.State, Event: string(state.EvMigrate), Reason: reason, At: now}
		if err := st.put(cur, rec, tr); err != nil {
			return nil, rep, err
		}
		if err := p.stageLegacyCheckpoint(col, id, now); err != nil {
			return nil, rep, err
		}
		built[id] = rec
		rep.Rebuilt++
		if needsMigratedSuccessor(rec) {
			requeued = append(requeued, id)
		}
	}
	for _, id := range requeued {
		rec := built[id]
		succ, err := p.findSuccessorV3(rec)
		if err != nil {
			return nil, rep, err
		}
		if succ == "" {
			continue
		}
		next := *rec
		next.SuccessorID = succ
		if err := st.put(rec, &next, nil); err != nil {
			return nil, rep, err
		}
	}
	for _, id := range orphans {
		has, err := p.opv2RowExists(id)
		if err != nil {
			return nil, rep, err
		}
		if has {
			continue
		}
		cur, err := p.loadRunV3(id)
		if err != nil {
			if !errors.Is(err, errOpsV3Undecodable) {
				return nil, rep, err
			}
			rep.Undecodable++
			opsV3Log.Warn("opv3 cutover projection: run record %s has no opv2 row and does not decode; left alone: %v", id, err)
			continue
		}
		if cur == nil || cur.V2RowHash == "" {
			continue
		}
		if err := st.del(cur); err != nil {
			return nil, rep, err
		}
		rep.Orphans++
	}
	rep.Duration = time.Since(start)
	if rep.Rebuilt > 0 || rep.Orphans > 0 {
		opsV3Log.Warn("opv3 cutover projection: %d of %d runs disagree with their opv2 row and are imported as rebuilt from it, %d runs whose opv2 row is gone are dropped (%d undecodable) in %s",
			rep.Rebuilt, rep.Checked, rep.Orphans, rep.Undecodable, rep.Duration.Round(time.Millisecond))
	}
	return col.projection(), rep, nil
}

// opsV3Collect is an opsV3Writes that keeps the writes: the opv3 rows set and
// the ranges deleted. Index and census keys are dropped on the way in (the
// cutover deletes those families by rule; keeping them would only cost memory).
type opsV3Collect struct {
	rows   map[string][]byte
	hidden []storage.Range
}

func newOpsV3Collect() *opsV3Collect { return &opsV3Collect{rows: map[string][]byte{}} }

func derivedOpsV3Key(k []byte) bool {
	return bytes.HasPrefix(k, []byte(opv3IxPrefix)) || string(k) == opv3MetaCountsKey
}

func (c *opsV3Collect) Set(key, value []byte, _ *pebble.WriteOptions) error {
	if derivedOpsV3Key(key) {
		return nil
	}
	c.rows[string(key)] = slices.Clone(value)
	return nil
}

func (c *opsV3Collect) Delete(key []byte, _ *pebble.WriteOptions) error {
	if derivedOpsV3Key(key) {
		return nil
	}
	end := append(slices.Clone(key), 0)
	return c.DeleteRange(key, end, nil)
}

func (c *opsV3Collect) DeleteRange(start, end []byte, _ *pebble.WriteOptions) error {
	for k := range c.rows {
		if k >= string(start) && k < string(end) {
			delete(c.rows, k)
		}
	}
	c.hidden = append(c.hidden, storage.Range{Start: slices.Clone(start), End: slices.Clone(end)})
	return nil
}

// projection returns the kept writes, the hidden ranges sorted and merged.
func (c *opsV3Collect) projection() *OpsV3Projection {
	slices.SortFunc(c.hidden, func(a, b storage.Range) int { return bytes.Compare(a.Start, b.Start) })
	var merged []storage.Range
	for _, r := range c.hidden {
		if n := len(merged); n > 0 && bytes.Compare(r.Start, merged[n-1].End) <= 0 {
			if bytes.Compare(r.End, merged[n-1].End) > 0 {
				merged[n-1].End = r.End
			}
			continue
		}
		merged = append(merged, r)
	}
	return &OpsV3Projection{Rows: c.rows, Hidden: merged}
}

// opv3IxPrefix is the common prefix of the opv3 index families.
var opv3IxPrefix = strings.TrimSuffix(opv3IxDefPrefix, "def:")
