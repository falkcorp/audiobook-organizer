// file: internal/books/cutover/m4/bigrun.go
// version: 0.2.0
// guid: 5c8e2a17-4d93-4b60-9f1e-73a6d0b2c845
// last-edited: 2026-12-07

package m4

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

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
//     stamp and every record of the run but its log lines, in parts of about
//     RunBatchBytes (a v1 operation's per-book results came to 467 MB in
//     the 2026-12-07 rehearsal); its rows stay;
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
	if del := deleteBytes(rr, c.logKeys); del > MaxRunDeleteBytes {
		// Step 3 is one batch, so a run whose other rows alone would make it
		// too big stops here, before anything of it is written.
		return fmt.Errorf("m4: run %q: deleting its rows besides its %d log lines takes one batch of about %d bytes, over %d", id, len(logs), del, MaxRunDeleteBytes)
	}
	b := w.Batch()
	if !resumed {
		if err := m.imp.Run(ctx, b, c.rec); err != nil {
			return fmt.Errorf("m4: import run %q: %w", id, err)
		}
	}
	if err := m.views.stage(ctx, b, w, c.rec.Kind); err != nil {
		return err
	}
	m.noteConverted(c, w, string(id))
	data := c.data
	data.Pages = rest
	parts := splitRunData(data, m.runBatch)
	for i, part := range parts {
		if err := m.imp.RunData(ctx, w.Batch(), id, part); err != nil {
			return fmt.Errorf("m4: import part %d of %d of the data of run %q: %w", i+1, len(parts), id, err)
		}
		if err := w.Flush(ctx); err != nil {
			return fmt.Errorf("m4: commit part %d of %d of run %q before its log lines: %w", i+1, len(parts), id, err)
		}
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
	m.logger.Info("m4: a run too large for one batch is imported in portions", "run", string(id), "data_parts", len(parts), "log_lines", len(logs), "resumed", resumed)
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

// MaxRunDeleteBytes bounds the last batch of a big run's import: the deletes
// of every row of the run but its log lines (which go with their portions),
// well under the store's batch limit.
const MaxRunDeleteBytes = 128 << 20

// deleteBytes is about the bytes the deletes of rr's rows but logKeys stage.
func deleteBytes(rr *runRows, logKeys [][]byte) int {
	logs := make(map[string]bool, len(logKeys))
	for _, k := range logKeys {
		logs[string(k)] = true
	}
	n := 0
	for _, kv := range rr.all() {
		if !logs[string(kv.Key)] {
			n += len(kv.Key) + 16
		}
	}
	return n
}

// splitRunData cuts d into parts of about limit bytes each, one or more, in
// d's own order. Every record RunData stages has a key of its own (a page's
// cursor, a checkpoint's name, a chunk's number, a row's ID), so the parts
// import what d does whichever batches carry them, and a part staged again
// (a resumed import) writes the same values under the same keys.
func splitRunData(d tasks.RunData, limit int) []tasks.RunData {
	var parts []tasks.RunData
	cur, size := tasks.RunData{}, 0
	empty := true
	next := func(n int) {
		if !empty && size+n > limit {
			parts = append(parts, cur)
			cur, size = tasks.RunData{}, 0
		}
		size += n
		empty = false
	}
	for _, p := range d.Pages {
		next(jsonSize(p))
		cur.Pages = append(cur.Pages, p)
	}
	names := make([]string, 0, len(d.Checkpoints))
	for name := range d.Checkpoints {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		v := d.Checkpoints[name]
		next(len(name) + len(v) + 64)
		if cur.Checkpoints == nil {
			cur.Checkpoints = map[string][]byte{}
		}
		cur.Checkpoints[name] = v
	}
	for _, ch := range d.Chunks {
		next(jsonSize(ch))
		cur.Chunks = append(cur.Chunks, ch)
	}
	for _, r := range d.Rows {
		next(len(r.ID) + len(r.Class) + len(r.State) + 64)
		cur.Rows = append(cur.Rows, r)
	}
	for _, mk := range d.Marks {
		next(len(mk) + 48)
		cur.Marks = append(cur.Marks, mk)
	}
	return append(parts, cur)
}

// jsonSize is about the bytes v stages: its JSON and a key.
func jsonSize(v any) int {
	raw, err := json.Marshal(v)
	if err != nil {
		return 1024
	}
	return len(raw) + 64
}
