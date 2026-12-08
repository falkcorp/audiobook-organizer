// file: internal/books/cutover/m4/reconciled.go
// version: 1.1.0
// guid: 4d2b8e61-73a9-4c05-b1f8-9e6a0c27d3b4
// last-edited: 2026-12-07

package m4

import (
	"bytes"
	"context"
	"errors"
	"iter"
	"slices"
	"sort"

	"github.com/falkcorp/mediacore/startprogress"
	"github.com/falkcorp/mediacore/storage"
)

// Reconciled is HEAD's boot reconcile of the v3 run records with their v2 rows
// (ReconcileOpsV3WithV2), kept in memory: the rows it would set and the key
// ranges it would delete. The step reads the legacy range through it, so every
// run it decodes is the run HEAD's reconcile would have left, without the
// reconcile writing the legacy keyspace: by the time M4 runs, the build's claims
// over the ops families are retired and refuse a Set.
//
// A store HEAD last booted cleanly reconciles to nothing (HEAD repairs every
// record at every boot), and the step then reads the legacy range directly.
type Reconciled struct {
	// Rows are the rows the reconcile would set, by key.
	Rows map[string][]byte
	// Hidden are the ranges it would delete, sorted by Start and disjoint. A key
	// in Rows is not hidden.
	Hidden []storage.Range
}

// reconciled is a Reconciled with what the step derives from it once, before
// the first Step: which of its rows the legacy range does not hold.
type reconciled struct {
	Reconciled
	// added are the keys of Rows the legacy range does not hold: the step
	// never deletes or sets aside such a key (it is not a Source row), and a run
	// record among them has no row of its own for the runner to hand over, so
	// the run's v2 operation row drives its import.
	added map[string]bool
	// sorted are the keys of Rows, sorted, for Scan.
	sorted []string
}

// reconciledGetUnit is how many reconcile rows newReconciled looks up per
// progress unit.
const reconciledGetUnit = 1000

func newReconciled(ctx context.Context, rc Reconciled, base storage.Reader) (*reconciled, error) {
	r := &reconciled{Reconciled: rc, added: map[string]bool{}}
	n := 0
	for k := range rc.Rows {
		if n++; n%reconciledGetUnit == 0 {
			startprogress.Report(ctx) // one Get per row: a progress unit per page of them
		}
		r.sorted = append(r.sorted, k)
		_, err := base.Get(ctx, []byte(k))
		switch {
		case errors.Is(err, storage.ErrNotFound):
			r.added[k] = true
		case err != nil:
			return nil, err
		}
	}
	slices.Sort(r.sorted)
	return r, nil
}

func (r *reconciled) empty() bool {
	return r == nil || (len(r.Rows) == 0 && len(r.Hidden) == 0)
}

// hidden reports whether the reconcile deletes key and sets no row there.
func (r *reconciled) hidden(key []byte) bool {
	if r.empty() {
		return false
	}
	if _, ok := r.Rows[string(key)]; ok {
		return false
	}
	i := sort.Search(len(r.Hidden), func(i int) bool { return bytes.Compare(r.Hidden[i].Start, key) > 0 })
	return i > 0 && bytes.Compare(key, r.Hidden[i-1].End) < 0
}

// isAdded reports whether key is a reconcile row the legacy range lacks.
func (r *reconciled) isAdded(key []byte) bool { return r != nil && r.added[string(key)] }

// reader is the legacy range as the reconcile would leave it.
type reconciledReader struct {
	base storage.Reader
	r    *reconciled
}

func (o reconciledReader) Get(ctx context.Context, key []byte) ([]byte, error) {
	if v, ok := o.r.Rows[string(key)]; ok {
		return slices.Clone(v), nil
	}
	if o.r.hidden(key) {
		return nil, storage.ErrNotFound
	}
	return o.base.Get(ctx, key)
}

// Scan merges the reconcile's rows in [Start, End) into the base scan and
// leaves out the rows it hides or replaces.
func (o reconciledReader) Scan(ctx context.Context, opts storage.ScanOptions) iter.Seq2[storage.KV, error] {
	in := func(k string) bool {
		return (opts.Start == nil || k >= string(opts.Start)) && (opts.End == nil || k < string(opts.End))
	}
	var mine []string
	for _, k := range o.r.sorted {
		if in(k) {
			mine = append(mine, k)
		}
	}
	if opts.Reverse {
		slices.Reverse(mine)
	}
	before := func(a, b string) bool { // a comes before b in the scan's order
		if opts.Reverse {
			return a > b
		}
		return a < b
	}
	baseOpts := opts
	baseOpts.Limit = 0
	return func(yield func(storage.KV, error) bool) {
		n := 0
		emit := func(kv storage.KV) bool {
			if opts.Limit > 0 && n >= opts.Limit {
				return false
			}
			n++
			if opts.KeysOnly {
				kv.Value = nil
			}
			return yield(kv, nil)
		}
		mineKV := func(k string) storage.KV {
			return storage.KV{Key: []byte(k), Value: slices.Clone(o.r.Rows[k])}
		}
		for kv, err := range o.base.Scan(ctx, baseOpts) {
			if err != nil {
				yield(storage.KV{}, err)
				return
			}
			k := string(kv.Key)
			for len(mine) > 0 && before(mine[0], k) {
				if !emit(mineKV(mine[0])) {
					return
				}
				mine = mine[1:]
			}
			if _, replaced := o.r.Rows[k]; replaced || o.r.hidden(kv.Key) {
				continue // a replaced row is emitted from mine, in order
			}
			if !emit(kv) {
				return
			}
		}
		for _, k := range mine {
			if !emit(mineKV(k)) {
				return
			}
		}
	}
}

// NewIterator is refused: the step reads the legacy range through Get and
// Scan only, and an iterator over the merged view is not built.
func (o reconciledReader) NewIterator(context.Context, storage.ScanOptions) (*storage.Iterator, error) {
	return nil, errors.New("m4: no iterator over the reconciled legacy range")
}

var _ storage.Reader = reconciledReader{}
