// file: internal/outcomes/ledger.go
// version: 1.0.0
// guid: 7e2f9a41-6c3d-4b58-a1d0-3f8c5e9b7d12
// last-edited: 2026-11-29

package outcomes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// KV is one key/value pair of a Backend write.
type KV struct{ Key, Value []byte }

// Backend is the few storage operations the ledger needs. NewPebbleBackend is
// the production implementation; the tests use an in-memory one.
type Backend interface {
	// Apply commits puts and deletes atomically.
	Apply(puts []KV, deletes [][]byte) error
	// Get returns the value at key and whether it exists.
	Get(key []byte) ([]byte, bool, error)
	// Scan calls fn for every key with the prefix, ascending, until fn returns
	// false. The slices are only valid during the call.
	Scan(prefix []byte, fn func(key, value []byte) bool) error
}

// Key layout, all under KeyPrefix.
//
//	outcome:l:<book>:<stage>            latest entry at the stage (ok or failed)
//	outcome:f:<book>:<stage>:<inv-ts>   failure history, newest first, bounded
//	outcome:s:<stage>:<book>            exists iff the latest entry is a failure;
//	                                    the value is its reason
//
// Book ids and stages contain no ':' (ULIDs / fixed codes), so a prefix scan
// is exact.
const KeyPrefix = "outcome:"

func lastKey(book string, st Stage) []byte {
	return []byte(fmt.Sprintf("%sl:%s:%s", KeyPrefix, book, st))
}
func failPrefix(book string, st Stage) []byte {
	return []byte(fmt.Sprintf("%sf:%s:%s:", KeyPrefix, book, st))
}
func failKey(book string, st Stage, at time.Time, seq uint32) []byte {
	// Inverted nanosecond timestamp: lexicographic ascending is newest first.
	inv := uint64(1<<63-1) - uint64(at.UnixNano())
	return []byte(fmt.Sprintf("%sf:%s:%s:%020d-%08x", KeyPrefix, book, st, inv, seq))
}
func stageIdxPrefix(st Stage) []byte { return []byte(fmt.Sprintf("%ss:%s:", KeyPrefix, st)) }
func stageIdxKey(st Stage, book string) []byte {
	return []byte(fmt.Sprintf("%ss:%s:%s", KeyPrefix, st, book))
}

// Ledger is the Backend-backed Recorder and Reader.
type Ledger struct {
	be  Backend
	now func() time.Time
	seq atomic.Uint32
	// mu serializes Record: a record reads the failure tail to trim it, and two
	// concurrent records for one book and stage would both keep a row the
	// bound should have dropped. The write rate is a few per file operation.
	mu sync.Mutex
}

// New returns a Ledger over be.
func New(be Backend) *Ledger { return &Ledger{be: be, now: time.Now} }

var (
	_ Recorder = (*Ledger)(nil)
	_ Reader   = (*Ledger)(nil)
)

// Record implements Recorder.
func (l *Ledger) Record(_ context.Context, e Entry) error {
	if e.BookID == "" || !e.Stage.Valid() {
		return fmt.Errorf("outcomes: record needs a book id and a known stage (book=%q stage=%q)", e.BookID, e.Stage)
	}
	if e.Result != ResultOK && e.Result != ResultFailed {
		return fmt.Errorf("outcomes: unknown result %q", e.Result)
	}
	if e.At.IsZero() {
		e.At = l.now()
	}
	if e.Result == ResultOK {
		e.Reason = ReasonOK
	} else {
		e.Reason = NormalizeReason(e.Reason)
	}
	e.Detail = clip(e.Detail)
	data, err := json.Marshal(e)
	if err != nil {
		return err
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	puts := []KV{{lastKey(e.BookID, e.Stage), data}}
	var dels [][]byte
	if e.Failed() {
		puts = append(puts,
			KV{failKey(e.BookID, e.Stage, e.At, l.seq.Add(1)), data},
			KV{stageIdxKey(e.Stage, e.BookID), []byte(e.Reason)})
		// Keep MaxFailuresPerStage rows including the one being added.
		keep := MaxFailuresPerStage - 1
		n := 0
		if err := l.be.Scan(failPrefix(e.BookID, e.Stage), func(k, _ []byte) bool {
			n++
			if n > keep {
				dels = append(dels, append([]byte(nil), k...))
			}
			return true
		}); err != nil {
			return err
		}
	} else {
		// A success ends the current failure; the history stays.
		dels = append(dels, stageIdxKey(e.Stage, e.BookID))
	}
	return l.be.Apply(puts, dels)
}

// Failures implements Reader.
func (l *Ledger) Failures(bookID string, stage Stage, limit int) ([]Entry, error) {
	if limit <= 0 {
		limit = MaxFailuresPerStage
	}
	stages := Stages
	if stage != "" {
		stages = []Stage{stage}
	}
	var out []Entry
	for _, st := range stages {
		n := 0
		var derr error
		if err := l.be.Scan(failPrefix(bookID, st), func(_, v []byte) bool {
			var e Entry
			if err := json.Unmarshal(v, &e); err != nil {
				// One corrupt row must not hide the rest of the history.
				derr = errors.Join(derr, err)
				return true
			}
			out = append(out, e)
			n++
			return n < limit
		}); err != nil {
			return nil, err
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].At.After(out[j].At) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// Last implements Reader.
func (l *Ledger) Last(bookID string) (map[Stage]Entry, error) {
	out := map[Stage]Entry{}
	for _, st := range Stages {
		v, ok, err := l.be.Get(lastKey(bookID, st))
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		var e Entry
		if json.Unmarshal(v, &e) == nil {
			out[st] = e
		}
	}
	return out, nil
}

// FailedBooks implements Reader.
func (l *Ledger) FailedBooks(stage Stage) (map[string]Reason, error) {
	out := map[string]Reason{}
	prefix := stageIdxPrefix(stage)
	err := l.be.Scan(prefix, func(k, v []byte) bool {
		out[string(k[len(prefix):])] = Reason(v)
		return true
	})
	return out, err
}
