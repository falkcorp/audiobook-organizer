// file: internal/books/cutover/m4/bigrun.go
// version: 0.1.0
// guid: 5c8e2a17-4d93-4b60-9f1e-73a6d0b2c845
// last-edited: 2026-12-07

package m4

import (
	"context"
	"fmt"

	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/datamigrate"
	"github.com/falkcorp/mediacore/tasks"
)

// DefaultRunBatchBytes is Config.RunBatchBytes' default: well under the
// store's batch limit (core.storage.max_batch_bytes, 256 MiB), which one run
// of a production store exceeded on its own (the 2026-12-07 rehearsal: a 717
// MB batch, a run with millions of log lines).
const DefaultRunBatchBytes = 16 << 20

// size is the bytes of every row of the run, keys and values.
func (r *runRows) size() int {
	n := 0
	for _, kv := range r.all() {
		n += len(kv.Key) + len(kv.Value)
	}
	return n
}

// importedRun is run id as the importer holds it, when an earlier batch
// imported it. An importer that cannot say (a test's) has imported nothing a
// step could find.
func (m *Migration) importedRun(ctx context.Context, b *storage.Batch, id string) (tasks.RunRecord, bool, error) {
	rd, ok := m.imp.(tasks.ImportedRunReader)
	if !ok {
		return tasks.RunRecord{}, false, nil
	}
	rec, found, err := rd.ImportedRun(ctx, b, tasks.RunID(id))
	if err != nil {
		return tasks.RunRecord{}, false, fmt.Errorf("m4: read back run %q: %w", id, err)
	}
	return rec, found, nil
}

// stepBigRun imports a run too large for one batch over several
// (StepWriter.Flush), in an order a crash at any point can resume from:
//
//  1. the record (unless resumed: an earlier boot committed it), the view
//     stamp and every record of the run but its log lines; its rows stay;
//  2. the log lines in portions of about RunBatchBytes, in page order, each
//     with the deletes of exactly the rows it was made from;
//  3. in the chunk's own batch, with the shard's cursor, the deletes of every
//     other row of the run, the driver last among them.
//
// Until 3 commits the driver row is there, so a boot that stopped is handed
// the run again and finds it imported (resumeBigRun). Everything but the log
// lines is re-staged from rows that are all still there, as the same values
// under the same keys. The log rows left are the tail of the run's line
// order, because each portion took the head of what was left.
func (m *Migration) stepBigRun(ctx context.Context, rr *runRows, c *converted, w *datamigrate.StepWriter, resumed bool) error {
	id := c.rec.ID
	logs, rest := splitLogPages(c.data.Pages)
	if len(logs) != len(c.logKeys) {
		return fmt.Errorf("m4: run %q: %d log pages from %d rows", id, len(logs), len(c.logKeys))
	}
	b := w.Batch()
	if !resumed {
		if err := m.imp.Run(ctx, b, c.rec); err != nil {
			return fmt.Errorf("m4: import run %q: %w", id, err)
		}
	}
	data := c.data
	data.Pages = rest
	if err := m.imp.RunData(ctx, b, id, data); err != nil {
		return fmt.Errorf("m4: import the data of run %q: %w", id, err)
	}
	if err := m.views.stage(ctx, b, w, c.rec.Kind); err != nil {
		return err
	}
	m.noteConverted(c, w, string(id))
	if err := w.Flush(ctx); err != nil {
		return fmt.Errorf("m4: commit run %q before its log lines: %w", id, err)
	}
	done := make(map[string]bool, len(c.logKeys))
	for start := 0; start < len(logs); {
		end, size := start, 0
		for end < len(logs) && (end == start || size < m.runBatch) {
			size += logPageSize(logs[end]) + len(c.logKeys[end])
			end++
		}
		if err := m.imp.RunData(ctx, w.Batch(), id, tasks.RunData{Pages: logs[start:end]}); err != nil {
			return fmt.Errorf("m4: import log lines %d..%d of run %q: %w", logs[start].Seq, logs[end-1].Seq, id, err)
		}
		for _, k := range c.logKeys[start:end] {
			if err := m.importedRow(w, k); err != nil {
				return err
			}
			done[string(k)] = true
		}
		if err := w.Flush(ctx); err != nil {
			return fmt.Errorf("m4: commit log lines %d..%d of run %q: %w", logs[start].Seq, logs[end-1].Seq, id, err)
		}
		start = end
	}
	m.bigRuns.Add(1)
	m.logger.Info("m4: a run too large for one batch is imported in portions", "run", string(id), "log_lines", len(logs), "resumed", resumed)
	return m.finishRun(rr, w, done)
}

// resumeBigRun carries on with the import of a big run an earlier boot began
// (stepBigRun): prior is the record it committed. The rows left are the run's
// every row but the log lines already imported, so they convert as before
// except that their log lines number 1..n where they are the run's last n:
// they are moved up to end at prior's last log number.
func (m *Migration) resumeBigRun(ctx context.Context, rr *runRows, prior tasks.RunRecord, w *datamigrate.StepWriter) error {
	c, reason := convert(rr)
	if reason != "" {
		// Every row left converted when the earlier boot began the run.
		return fmt.Errorf("m4: run %q, part imported by an earlier boot, no longer converts: %s", rr.id, reason)
	}
	n := uint64(len(c.logKeys))
	if n > prior.Seq.Log {
		return fmt.Errorf("m4: run %q, part imported by an earlier boot, has %d log lines left of %d", rr.id, n, prior.Seq.Log)
	}
	off := prior.Seq.Log - n
	for i := range c.data.Pages {
		if c.data.Pages[i].Page == tasks.PageLog {
			c.data.Pages[i].Seq += off
		}
	}
	c.rec = prior
	m.logger.Info("m4: a run part imported by an earlier boot is carried on", "run", rr.id, "log_lines_left", n)
	return m.stepBigRun(ctx, rr, c, w, true)
}

// splitLogPages is pages' log lines, in order, and the rest.
func splitLogPages(pages []tasks.PageEntry) (logs, rest []tasks.PageEntry) {
	for _, p := range pages {
		if p.Page == tasks.PageLog {
			logs = append(logs, p)
		} else {
			rest = append(rest, p)
		}
	}
	return logs, rest
}

// logPageSize is about the bytes a log page stages: its line and the page key.
func logPageSize(p tasks.PageEntry) int {
	n := 64 + len(p.Log.Level) + len(p.Log.Message)
	for k, v := range p.Log.Fields {
		n += len(k) + len(v) + 6
	}
	return n
}
