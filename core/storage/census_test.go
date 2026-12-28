// file: core/storage/census_test.go
// guid: 5a0c7be4-2f19-4d63-9e87-c1b04d72a6f8

package storage

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"
)

// censusStore is a gotham store with n joker keys.
func censusStore(t *testing.T, n int) *Admin {
	t.Helper()
	e := newEnv(t, OwnerSpec{Owner: "gotham", Enabled: true, Spec: Spec{Claims: gothamClaims()}})
	db := e.open()
	g, _ := db.Legacy("gotham")
	for i := range n {
		if err := g.Set(context.Background(), fmt.Appendf(nil, "joker:%06d", i), []byte("ha")); err != nil {
			t.Fatal(err)
		}
	}
	return db.Admin()
}

// TestAdminCensusReopensItsIterator: a census that reopens its iterator at every
// check counts exactly what one iterator counts, and reports as it goes.
func TestAdminCensusReopensItsIterator(t *testing.T) {
	ctx := context.Background()
	a := censusStore(t, 2*censusStride+7)
	one, err := a.census(ctx, nil, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	var seen []uint64
	many, err := a.census(ctx, func(keys uint64) { seen = append(seen, keys) }, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(one, many) {
		t.Errorf("reopened census = %+v, want %+v", many, one)
	}
	if want := []uint64{censusStride, 2 * censusStride}; !reflect.DeepEqual(seen, want) {
		t.Errorf("progress = %v, want %v", seen, want)
	}
}

// TestAdminCensusStopsWhenCancelled: a cancel during the pass ends it.
func TestAdminCensusStopsWhenCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a := censusStore(t, 2*censusStride+7)
	calls := 0
	_, err := a.Census(ctx, func(uint64) { calls++; cancel() })
	if !errors.Is(err, context.Canceled) || calls != 1 {
		t.Errorf("census = %v after %d reports, want context.Canceled after 1", err, calls)
	}
}
