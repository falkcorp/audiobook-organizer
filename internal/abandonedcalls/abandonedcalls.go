// file: internal/abandonedcalls/abandonedcalls.go
// version: 1.0.0
// guid: 527683ce-77c3-4dd7-96b8-5a0c09cccdc8
// last-edited: 2026-12-07

// Package abandonedcalls exports audiobook_organizer_ops_abandoned_calls, the
// books series that counts uncancellable calls (a file stat on a stuck mount)
// abandoned after their time bound whose goroutine has not returned yet.
//
// It is books' own observable on the "books" scope (05-metrics §13). Until the
// tasks flip it was one of HEAD's operations instruments (internal/opsmetrics),
// which is inert under the flip, so the series went unexported; both sources
// moved here together in one change (F5-18 step 4c, MOD10-7). The series name,
// unit and source label are unchanged, so the deploy rules need no edit.
package abandonedcalls

import (
	"context"
	"sync"
	"sync/atomic"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"

	"github.com/falkcorp/audiobook-organizer/internal/telemetry"
)

// Source names. The set is closed: each is a call site that owns a
// process-wide abandoned counter, and the name becomes a metric attribute.
const (
	SourceRepairsResolver     = "repairs_resolver"
	SourceRetiredVersionsStat = "retired_versions_stat"
)

// Scope is the meter scope the gauge is created on.
const Scope = "books"

// Gauge is the ops.abandoned_calls instrument of one meter provider and the
// counters it reads.
type Gauge struct {
	gauge metric.Int64ObservableGauge

	mu   sync.Mutex
	src  map[uint64]source
	next uint64
}

type source struct {
	name  string
	count *atomic.Int64
}

// New creates the gauge on mp. The metric API returns a no-op instrument
// alongside any error, so a failure degrades to a missing series.
func New(mp metric.MeterProvider) *Gauge {
	m := telemetry.MeterFrom(mp, Scope)
	g := &Gauge{src: map[uint64]source{}}
	g.gauge, _ = m.Int64ObservableGauge("audiobook_organizer.ops.abandoned_calls",
		metric.WithUnit("{call}"),
		metric.WithDescription("Uncancellable calls (file stats on a stuck mount, tag parses) abandoned after their time bound whose goroutine has not returned yet, by source. Each holds an OS thread until the mount answers; a value that stays above zero is a dead mount."))
	_, _ = m.RegisterCallback(g.observe, g.gauge)
	return g
}

// observe reports each source's counter, summing sources that share a name
// (several resolvers or tests on one provider).
func (g *Gauge) observe(_ context.Context, o metric.Observer) error {
	g.mu.Lock()
	sums := map[string]int64{}
	for _, s := range g.src {
		sums[s.name] += s.count.Load()
	}
	g.mu.Unlock()
	for name, n := range sums {
		o.ObserveInt64(g.gauge, n, metric.WithAttributes(telemetry.Source.String(name)))
	}
	return nil
}

// Register adds count, the counter a boundedcall.Call feeds with its
// abandoned-goroutine total, under name, and returns the function that
// removes it (idempotent). The series exists at 0 from registration. name must
// be one of the Source constants (a call site, never a path or a run id).
func (g *Gauge) Register(name string, count *atomic.Int64) (unregister func()) {
	g.mu.Lock()
	g.next++
	id := g.next
	g.src[id] = source{name: name, count: count}
	g.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			g.mu.Lock()
			delete(g.src, id)
			g.mu.Unlock()
		})
	}
}

var (
	defaultOnce sync.Once
	defaultG    *Gauge
)

// Default is the process's gauge on the global meter provider, created on
// first use. Call it lazily, never from a package init(): the meter's
// instrumentation version is read from telemetry.Version() when it is built,
// and package init runs before main hands the link-time version to
// telemetry.SetVersion, so an init-time call would stamp the scope "unknown".
func Default() *Gauge {
	defaultOnce.Do(func() { defaultG = New(otel.GetMeterProvider()) })
	return defaultG
}
