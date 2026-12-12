// file: core/audit/metrics.go
// version: 1.0.1
// guid: ffb1852e-0096-4611-a141-42810be96120
// last-edited: 2026-12-12

package audit

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"
	"sync/atomic"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/falkcorp/mediacore/metrics"
)

// The values of audit_write_errors_total's path label (05-rbac §11).
const (
	pathSync  = "sync"
	pathAsync = "async"
)

// recordKey is one series of audit_records_total.
type recordKey struct {
	namespace string
	outcome   Outcome
}

// counters are the store's own tallies. The instruments of Instrument read
// them when the registry is collected, so nothing is recorded on the write
// path but an increment, and a record written before the instruments exist
// (the kernel builds the store before P4b, the metrics Provider at P5) is
// still counted.
type counters struct {
	mu      sync.Mutex
	records map[recordKey]uint64

	// dropped is audit_dropped_total: every event lost, whatever the cause.
	// byCause splits it, so a record that reports losses can name each part
	// once and its total is their sum (never the metric, which also counts
	// the emits after the writer stopped, dropAfterStop).
	dropped    atomic.Uint64
	byCause    [dropCauses]atomic.Uint64
	syncErrs   atomic.Uint64
	asyncErrs  atomic.Uint64
	pruned     atomic.Uint64 // nothing prunes until the tasks flip registers core.audit.prune
	instrument atomic.Bool
}

// record counts one record by the namespace of its action and its outcome.
func (c *counters) record(r Record) {
	k := recordKey{namespace: namespaceOf(r.Action), outcome: r.Outcome}
	c.mu.Lock()
	if c.records == nil {
		c.records = map[recordKey]uint64{}
	}
	c.records[k]++
	c.mu.Unlock()
}

// dropCause is why an event was lost. Each loss has exactly one.
type dropCause int

const (
	dropQueueFull    dropCause = iota // Emit found the queue full
	dropBuildRefused                  // the event failed the action or outcome rules
	dropBatchFailed                   // a batch the running writer could not write
	dropAtStop                        // what the stop's drain could not write
	dropAfterStop                     // an Emit after the writer stopped: counted, never persisted
	dropCauses
)

// drop counts n events lost to cause.
func (c *counters) drop(cause dropCause, n int) {
	if n > 0 {
		c.byCause[cause].Add(uint64(n))
		c.dropped.Add(uint64(n))
	}
}

// lossParts is the losses a records-lost record reports, one field per cause.
// Total is their sum and nothing else: emits after the writer stopped are not
// among them (they are logged by the kernel's stop, PostStopEmits).
type lossParts struct {
	AtStop, QueueFull, BuildRefused, BatchFailed uint64
}

func (p lossParts) total() uint64 { return p.AtStop + p.QueueFull + p.BuildRefused + p.BatchFailed }

func (c *counters) lossParts() lossParts {
	return lossParts{
		AtStop:       c.byCause[dropAtStop].Load(),
		QueueFull:    c.byCause[dropQueueFull].Load(),
		BuildRefused: c.byCause[dropBuildRefused].Load(),
		BatchFailed:  c.byCause[dropBatchFailed].Load(),
	}
}

// eventsOf is how many events recs stand for: a fold of n denials is n, not 1.
func eventsOf(recs []Record) int {
	n := 0
	for _, r := range recs {
		if r.Coalesced > 1 {
			n += int(r.Coalesced)
		} else {
			n++
		}
	}
	return n
}

// writeError counts one failed write on path.
func (c *counters) writeError(path string) {
	if path == pathAsync {
		c.asyncErrs.Add(1)
		return
	}
	c.syncErrs.Add(1)
}

// snapshotRecords copies the records series.
func (c *counters) snapshotRecords() map[recordKey]uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[recordKey]uint64, len(c.records))
	maps.Copy(out, c.records)
	return out
}

// Instrument registers the store's instruments on sc, the core "audit" scope
// (05-rbac §11; labels namespace, outcome and path), as observables over the
// store's counters:
//
//	<ns>_audit_records_total{namespace,outcome}
//	<ns>_audit_dropped_total
//	<ns>_audit_queue_depth
//	<ns>_audit_write_errors_total{path}
//	<ns>_audit_pruned_total
//
// Both paths of write_errors are always exported, so a dashboard sees a zero
// before the first failure. audit_pruned_total stays 0 until the tasks flip
// registers core.audit.prune. It is called once: New does it when Deps.Metrics
// is set, the kernel after P5 when the store was built before the Provider
// existed.
func (s *Store) Instrument(sc *metrics.Scope) error {
	if sc == nil {
		return errors.New("audit: Instrument needs the core audit scope")
	}
	if !s.ctr.instrument.CompareAndSwap(false, true) {
		return errors.New("audit: the store is already instrumented")
	}
	m, prefix := sc.Meter(), sc.Prefix()
	records, err := m.Int64ObservableCounter(prefix+".records",
		metric.WithDescription("Audit records written, by the namespace of the action and the outcome (05-rbac §11)."))
	if err != nil {
		return fmt.Errorf("audit: records counter: %w", err)
	}
	dropped, err := m.Int64ObservableCounter(prefix+".dropped",
		metric.WithDescription("Async audit events lost: a full queue, a stopped store, a refused event or a failed batch (05-rbac §7.3)."))
	if err != nil {
		return fmt.Errorf("audit: dropped counter: %w", err)
	}
	depth, err := m.Int64ObservableGauge(prefix+".queue_depth",
		metric.WithDescription("Async audit events waiting for the writer."))
	if err != nil {
		return fmt.Errorf("audit: queue depth gauge: %w", err)
	}
	werrs, err := m.Int64ObservableCounter(prefix+".write_errors",
		metric.WithDescription("Failed audit writes, by path: sync (Record, RecordIn) or async (the writer)."))
	if err != nil {
		return fmt.Errorf("audit: write errors counter: %w", err)
	}
	pruned, err := m.Int64ObservableCounter(prefix+".pruned",
		metric.WithDescription("Audit records deleted by retention."))
	if err != nil {
		return fmt.Errorf("audit: pruned counter: %w", err)
	}
	_, err = m.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		for k, n := range s.ctr.snapshotRecords() {
			o.ObserveInt64(records, int64(n), metric.WithAttributes(
				attribute.String("namespace", k.namespace), attribute.String("outcome", string(k.outcome))))
		}
		o.ObserveInt64(dropped, int64(s.ctr.dropped.Load()))
		o.ObserveInt64(depth, int64(len(s.q)))
		o.ObserveInt64(werrs, int64(s.ctr.syncErrs.Load()), metric.WithAttributes(attribute.String("path", pathSync)))
		o.ObserveInt64(werrs, int64(s.ctr.asyncErrs.Load()), metric.WithAttributes(attribute.String("path", pathAsync)))
		o.ObserveInt64(pruned, int64(s.ctr.pruned.Load()))
		return nil
	}, records, dropped, depth, werrs, pruned)
	if err != nil {
		return fmt.Errorf("audit: metrics callback: %w", err)
	}
	return nil
}
