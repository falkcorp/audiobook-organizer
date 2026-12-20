// file: internal/server/handlers/activity_opfacts.go
// guid: 05153190-2a02-4f61-a505-88ceb8baa1ad

package handlers

import (
	"context"
	"sync"
)

// ActivityCoreRunKinds is ActivityCoreRuns that also names the run's kind when
// the caller may view it. Core's view rule is a function of the caller and the
// run's kind alone (the executor's Get asks viewer.may(rec.Kind)), so once one
// run of a kind is visible to a request, every run of that kind is, and the
// activity listing need not read each one: with tens of thousands of runs on a
// page that read was most of a 28-second request. A core handle without it is
// asked of every run.
type ActivityCoreRunKinds interface {
	VisibleKind(ctx context.Context, id string) (kind string, err error)
}

// opFactKind is what is known of an operation id for good, whoever asks.
type opFactKind uint8

const (
	// opFactPlain: an operations_v2 row or v3 run exists whose definition is not
	// a Repairs one. MayRead and MayReadRun answer true for it for every caller,
	// and a record's definition never changes, so no request reads it again.
	opFactPlain opFactKind = iota + 1
	// opFactCore: neither record exists and core has a run of kind. Whether the
	// caller sees it is still core's call per request (opVisibility.coreKinds).
	opFactCore
	// opFactGone: no record anywhere for an id of a day already folded into a
	// daily digest (opVisibility.verdict's settled). Records are written when an
	// operation starts and pruned later, never written after, so the id stays
	// unknown and its rows are judged by their own type and tags.
	opFactGone
)

type opFact struct {
	kind     opFactKind
	coreKind string
}

// opFactCacheLimit bounds the cache: past it the cache starts over, which costs
// one read per operation again and nothing else. An entry is a ULID and, for a
// core run, a kind name: about 100 bytes, so ~20 MB at the limit.
const opFactCacheLimit = 200_000

// opFactCache remembers, across requests, the facts about operation ids that
// never change (opFactKind), so the listing does not read the same records on
// every page load and every sources poll. The zero value is not usable; a nil
// *opFactCache remembers nothing.
type opFactCache struct {
	mu    sync.RWMutex
	facts map[string]opFact
}

func newOpFactCache() *opFactCache {
	return &opFactCache{facts: make(map[string]opFact)}
}

func (c *opFactCache) get(id string) (opFact, bool) {
	if c == nil {
		return opFact{}, false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	f, ok := c.facts[id]
	return f, ok
}

func (c *opFactCache) put(id string, f opFact) {
	if c == nil || id == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.facts) >= opFactCacheLimit {
		c.facts = make(map[string]opFact)
	}
	c.facts[id] = f
}
