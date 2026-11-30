// file: internal/outcomes/ledger.go
// version: 1.0.2
// guid: 7e2f9a41-6c3d-4b58-a1d0-3f8c5e9b7d12
// last-edited: 2026-11-29

package outcomes

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

var ledgerLog = logger.New("outcomes")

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

// Key layout, all under KeyPrefix except the archive.
//
//	outcome:l:<book>:<stage>            latest entry at the stage (ok or failed)
//	outcome:f:<book>:<stage>:<id>       recent failure rows, newest first;
//	                                    id = <inverted ts>-<seq>
//	outcome:s:<stage>:<book>            exists iff the latest entry is a failure;
//	                                    the value is its reason
//	outcomearchive:<book>:<stage>       the folded older failures (archive.go)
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
func failID(at time.Time, seq uint32) string {
	// Inverted nanosecond timestamp: lexicographic ascending is newest first.
	inv := uint64(1<<63-1) - uint64(at.UnixNano())
	return fmt.Sprintf("%020d-%08x", inv, seq)
}
func stageIdxPrefix(st Stage) []byte { return []byte(fmt.Sprintf("%ss:%s:", KeyPrefix, st)) }
func stageIdxKey(st Stage, book string) []byte {
	return []byte(fmt.Sprintf("%ss:%s:%s", KeyPrefix, st, book))
}

// Option configures a Ledger.
type Option func(*Ledger)

// WithRetentionFunc reads the retention on every record, so a settings change
// applies without a restart.
func WithRetentionFunc(f func() Retention) Option {
	return func(l *Ledger) { l.retFn = f }
}

// WithRedactRoots supplies the configured library roots, read on every record.
// Detail text that contains a root has it replaced by <library> (see
// SanitizeDetail); every other absolute path is reduced to its base name.
func WithRedactRoots(f func() []string) Option {
	return func(l *Ledger) { l.rootsFn = f }
}

func (l *Ledger) redactRoots() []string {
	if l.rootsFn == nil {
		return nil
	}
	return l.rootsFn()
}

// retention is the current Retention.
func (l *Ledger) retention() Retention {
	r := l.ret
	if l.retFn != nil {
		r = l.retFn()
	}
	if r.Window < 0 {
		r.Window = 0
	}
	if r.MinRecent < 0 {
		r.MinRecent = 0
	}
	return r
}

// Ledger is the Backend-backed Recorder and Reader.
type Ledger struct {
	be    Backend
	now   func() time.Time
	ret   Retention
	retFn func() Retention
	// rootsFn returns the configured library roots, scrubbed from Detail.
	rootsFn func() []string
	seq     atomic.Uint32
	// mu serializes Record: a record reads the failure rows to fold the old
	// ones, and two concurrent records for one book and stage would both fold
	// from the same archive and lose one fold. The write rate is a few per
	// file operation.
	mu sync.Mutex
}

// New returns a Ledger over be.
func New(be Backend, opts ...Option) *Ledger {
	l := &Ledger{be: be, now: time.Now, ret: DefaultRetention()}
	for _, o := range opts {
		o(l)
	}
	return l
}

var (
	_ Recorder = (*Ledger)(nil)
	_ Reader   = (*Ledger)(nil)
)

// Record implements Recorder.
//
// Every record also folds the book's old failure rows at that stage into the
// archive, in the SAME atomic Backend.Apply as the new row: an entry is in the
// recent rows or in the archive, never both and never neither, whatever
// instant the process dies at. A fold is idempotent (archive items are keyed by
// the row id), so a replay after a backend that applied the archive write but
// not the deletes cannot double an entry.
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
	e.Detail = SanitizeDetail(e.Detail, l.redactRoots()...)
	data, err := json.Marshal(e)
	if err != nil {
		return err
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	puts := []KV{{lastKey(e.BookID, e.Stage), data}}
	var dels [][]byte
	var fresh *rowRef
	if e.Failed() {
		id := failID(e.At, l.seq.Add(1))
		fresh = &rowRef{id: id, e: e}
		puts = append(puts,
			KV{append(failPrefix(e.BookID, e.Stage), id...), data},
			KV{stageIdxKey(e.Stage, e.BookID), []byte(e.Reason)})
	} else {
		// A success ends the current failure; the history stays.
		dels = append(dels, stageIdxKey(e.Stage, e.BookID))
	}
	foldPuts, foldDels, err := l.foldOld(e.BookID, e.Stage, fresh)
	if err != nil {
		return err
	}
	return l.be.Apply(append(puts, foldPuts...), append(dels, foldDels...))
}

// rowRef is a recent failure row (its id and entry).
type rowRef struct {
	id string
	e  Entry
}

// foldOld returns the writes that move the book's old failure rows at stage
// into the archive. fresh is the row being added in the same batch (not yet
// stored): it counts toward the newest-MinRecent rank and never folds.
func (l *Ledger) foldOld(book string, st Stage, fresh *rowRef) ([]KV, [][]byte, error) {
	ret := l.retention()
	prefix := failPrefix(book, st)
	rows := make([]rowRef, 0, ret.MinRecent+1)
	var keys [][]byte
	if fresh != nil {
		rows = append(rows, *fresh)
		keys = append(keys, nil)
	}
	// Scan is ascending = newest first; fresh is newer than every stored row.
	if err := l.be.Scan(prefix, func(k, v []byte) bool {
		var e Entry
		if json.Unmarshal(v, &e) != nil {
			return true // an unreadable row is left alone, never folded away
		}
		rows = append(rows, rowRef{id: string(k[len(prefix):]), e: e})
		keys = append(keys, append([]byte(nil), k...))
		return true
	}); err != nil {
		return nil, nil, err
	}
	cutoff := l.now().Add(-ret.Window)
	var fold []archiveItem
	var dels [][]byte
	for i, r := range rows {
		if i < ret.MinRecent || !r.e.At.Before(cutoff) {
			continue
		}
		if keys[i] == nil {
			continue // the fresh row (only when Window is 0 and MinRecent is 0)
		}
		fold = append(fold, archiveItem{ID: r.id, At: r.e.At.UnixNano(), Reason: r.e.Reason,
			OpID: r.e.OpID, Detail: r.e.Detail, FileID: r.e.FileID})
		dels = append(dels, keys[i])
	}
	if len(fold) == 0 {
		return nil, nil, nil
	}
	existing, err := l.readArchiveItems(book, st)
	if err != nil {
		// An unreadable archive is never overwritten: that would lose it. The
		// old rows stay unfolded and the next record tries again. The new row
		// is still stored: returning the error here would drop it, and every
		// later record for this book and stage with it, for as long as the
		// archive stays unreadable.
		ledgerLog.Warn("outcome archive unreadable for book %s stage %s; old failure rows left unfolded: %s",
			logger.SanitizeLogValue(book), logger.SanitizeLogValue(string(st)), logger.SanitizeLogValue(err.Error()))
		return nil, nil, nil
	}
	seen := make(map[string]struct{}, len(existing))
	for _, it := range existing {
		seen[it.ID] = struct{}{}
	}
	merged := existing
	for _, it := range fold {
		if _, dup := seen[it.ID]; !dup {
			merged = append(merged, it)
		}
	}
	blob, _, err := encodeArchive(merged)
	if err != nil {
		return nil, nil, err
	}
	return []KV{{archiveKey(book, st), blob}}, dels, nil
}

func (l *Ledger) readArchiveItems(book string, st Stage) ([]archiveItem, error) {
	v, ok, err := l.be.Get(archiveKey(book, st))
	if err != nil || !ok {
		return nil, err
	}
	return decodeArchiveItems(v)
}

// Failures implements Reader.
func (l *Ledger) Failures(bookID string, stage Stage, limit int) ([]Entry, error) {
	stages := Stages
	if stage != "" {
		stages = []Stage{stage}
	}
	var out []Entry
	for _, st := range stages {
		n := 0
		if err := l.be.Scan(failPrefix(bookID, st), func(_, v []byte) bool {
			var e Entry
			if err := json.Unmarshal(v, &e); err != nil {
				return true // one corrupt row must not hide the rest
			}
			out = append(out, e)
			n++
			return limit <= 0 || n < limit
		}); err != nil {
			return nil, err
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].At.After(out[j].At) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// ArchiveSummaries implements Reader.
func (l *Ledger) ArchiveSummaries(bookID string) (map[Stage]ArchiveSummary, error) {
	out := map[Stage]ArchiveSummary{}
	for _, st := range Stages {
		v, ok, err := l.be.Get(archiveKey(bookID, st))
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		s, err := decodeArchiveSummary(v)
		if err != nil {
			return nil, err
		}
		out[st] = s
	}
	return out, nil
}

// Archived implements Reader.
func (l *Ledger) Archived(bookID string, stage Stage) ([]Entry, error) {
	items, err := l.readArchiveItems(bookID, stage)
	if err != nil {
		return nil, err
	}
	out := make([]Entry, 0, len(items))
	for _, it := range items {
		out = append(out, Entry{BookID: bookID, Stage: stage, Result: ResultFailed, Reason: it.Reason,
			At: time.Unix(0, it.At).UTC(), OpID: it.OpID, Detail: it.Detail, FileID: it.FileID})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].At.After(out[j].At) })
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
