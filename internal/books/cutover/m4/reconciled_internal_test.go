// file: internal/books/cutover/m4/reconciled_internal_test.go
// version: 1.0.0
// guid: 3a8f5c20-6d1e-4b97-8c43-f0e2a7b9d516
// last-edited: 2026-12-07

package m4

import (
	"context"
	"errors"
	"iter"
	"slices"
	"strings"
	"testing"

	"github.com/falkcorp/mediacore/storage"
)

// mapReader is a storage.Reader over a sorted map, for the overlay's tests.
type mapReader map[string]string

func (m mapReader) Get(_ context.Context, k []byte) ([]byte, error) {
	if v, ok := m[string(k)]; ok {
		return []byte(v), nil
	}
	return nil, storage.ErrNotFound
}

func (m mapReader) Scan(_ context.Context, o storage.ScanOptions) iter.Seq2[storage.KV, error] {
	var keys []string
	for k := range m {
		if (o.Start == nil || k >= string(o.Start)) && (o.End == nil || k < string(o.End)) {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	if o.Reverse {
		slices.Reverse(keys)
	}
	return func(yield func(storage.KV, error) bool) {
		for _, k := range keys {
			if !yield(storage.KV{Key: []byte(k), Value: []byte(m[k])}, nil) {
				return
			}
		}
	}
}

func (m mapReader) NewIterator(context.Context, storage.ScanOptions) (*storage.Iterator, error) {
	return nil, errors.New("unused")
}

// The reconciled view: rows set by the reconcile replace or add, hidden ranges
// vanish, and a scan merges both in order, either way, under a limit.
func TestReconciledReader_MergesSetsAndHides(t *testing.T) {
	ctx := context.Background()
	base := mapReader{"a": "1", "b": "2", "c": "3", "d1": "4", "d2": "5", "e": "6"}
	rc, err := newReconciled(ctx, Reconciled{
		Rows:   map[string][]byte{"b": []byte("B"), "bb": []byte("BB"), "d15": []byte("D")},
		Hidden: []storage.Range{{Start: []byte("d"), End: []byte("e")}},
	}, base)
	if err != nil {
		t.Fatal(err)
	}
	o := reconciledReader{base: base, r: rc}
	scan := func(opts storage.ScanOptions) string {
		var out []string
		for kv, err := range o.Scan(ctx, opts) {
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, string(kv.Key)+"="+string(kv.Value))
		}
		return strings.Join(out, " ")
	}
	if got, want := scan(storage.ScanOptions{}), "a=1 b=B bb=BB c=3 d15=D e=6"; got != want {
		t.Errorf("scan = %q, want %q", got, want)
	}
	if got, want := scan(storage.ScanOptions{Reverse: true, Limit: 4}), "e=6 d15=D c=3 bb=BB"; got != want {
		t.Errorf("reverse scan = %q, want %q", got, want)
	}
	if got, want := scan(storage.ScanOptions{Start: []byte("b"), End: []byte("c")}), "b=B bb=BB"; got != want {
		t.Errorf("bounded scan = %q, want %q", got, want)
	}
	if _, err := o.Get(ctx, []byte("d1")); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("hidden d1: %v", err)
	}
	if v, _ := o.Get(ctx, []byte("d15")); string(v) != "D" {
		t.Errorf("a set row inside a hidden range reads %q", v)
	}
	if !rc.isAdded([]byte("bb")) || rc.isAdded([]byte("b")) {
		t.Error("added: want bb (not in the base) and not b (replaced)")
	}
}
