// file: core/tasks/native_list_test.go
// guid: 54b0ffa0-d35a-4993-9eb0-fb450c5516cc

package tasks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/internal/taskstore"
	"github.com/falkcorp/mediacore/storage"
)

// listSeed stores n finished runs, one a minute, each with a result of size
// bytes, and returns their IDs newest first.
func listSeed(t testing.TB, e nativeEnv, n, size int) []RunID {
	t.Helper()
	result := json.RawMessage(`"` + string(bytes.Repeat([]byte("x"), size)) + `"`)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ids := make([]RunID, 0, n)
	for start := 0; start < n; start += 500 {
		b := e.ks.NewIndexedBatch()
		for i := start; i < min(start+500, n); i++ {
			at := base.Add(time.Duration(i) * time.Minute)
			rec := RunRecord{Result: result, RunView: RunView{
				ID: RunID(fmt.Sprintf("run-%06d", i)), Kind: "gotham.patrol", State: StateSucceeded,
				Created: at, Started: at, Finished: at.Add(time.Second),
			}}
			if err := e.runs.Insert(context.Background(), b, rec); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, rec.ID)
		}
		if err := b.Commit(context.Background(), storage.NoSync); err != nil {
			t.Fatal(err)
		}
	}
	slices.Reverse(ids)
	return ids
}

func listIDs(e nativeEnv, q RunQuery) (ids []RunID, errs []error) {
	for rec, err := range e.runs.List(context.Background(), q) {
		if err != nil {
			errs = append(errs, err)
			continue
		}
		ids = append(ids, rec.ID)
	}
	return ids, errs
}

// TestList_PageIsFilledPastARowThatDoesNotDecode: a row whose listed fields
// read but whose whole record does not is reported and hidden, and the page
// still holds Limit runs: a caller takes a short page for the end of the list.
func TestList_PageIsFilledPastARowThatDoesNotDecode(t *testing.T) {
	e := newNativeEnv(t)
	want := listSeed(t, e, 20, 8)
	bad := want[2]
	raw, found, err := e.runs.st.Get(t.Context(), taskstore.RunKey(string(bad)))
	if err != nil || !found {
		t.Fatal(found, err)
	}
	broken := bytes.Replace(raw, []byte(`"Attempt":0`), []byte(`"Attempt":"x"`), 1)
	if bytes.Equal(raw, broken) {
		t.Fatal("the stored row has no Attempt member to break")
	}
	if err := e.commit(t, func(b *storage.Batch) error {
		return errors.Join(e.runs.st.ExpectValue(b, taskstore.RunKey(string(bad)), raw), e.runs.st.Set(b, taskstore.RunKey(string(bad)), broken))
	}); err != nil {
		t.Fatal(err)
	}
	want = slices.Delete(slices.Clone(want), 2, 3)
	for name, q := range map[string]RunQuery{
		"every run": {RunFilter: RunFilter{Limit: 5}},
		"by kind":   {Kinds: []Kind{"gotham.patrol"}, RunFilter: RunFilter{Limit: 5}},
		"by state":  {RunFilter: RunFilter{States: []RunState{StateSucceeded}, Limit: 5}},
	} {
		got, errs := listIDs(e, q)
		if !slices.Equal(got, want[:5]) {
			t.Errorf("%s: List = %v, want %v", name, got, want[:5])
		}
		if len(errs) != 1 || !errors.Is(errs[0], ErrRunMalformed) {
			t.Errorf("%s: errors = %v, want one ErrRunMalformed", name, errs)
		}
	}
}

// TestList_PagesCoverTheHistoryOnce walks a history much longer than a page.
func TestList_PagesCoverTheHistoryOnce(t *testing.T) {
	e := newNativeEnv(t)
	want := listSeed(t, e, 101, 8)
	var got []RunID
	var after RunID
	for {
		page, errs := listIDs(e, RunQuery{RunFilter: RunFilter{After: after, Limit: 10}})
		if len(errs) > 0 {
			t.Fatal(errs)
		}
		got = append(got, page...)
		if len(page) < 10 {
			break
		}
		after = page[len(page)-1]
	}
	if !slices.Equal(got, want) {
		t.Errorf("pages = %d runs, want the %d stored ones in order", len(got), len(want))
	}
}

// TestList_DoesNotReadResultsOffThePage: listing a few runs must not cost the
// stored results of all of them. On a long history that was 0.5 GB a request.
func TestList_DoesNotReadResultsOffThePage(t *testing.T) {
	const runs, size = 400, 32 << 10
	e := newNativeEnv(t)
	listSeed(t, e, runs, size)
	res := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if ids, errs := listIDs(e, RunQuery{RunFilter: RunFilter{Limit: 5}}); len(ids) != 5 || len(errs) != 0 {
				b.Fatalf("List = %v, %v", ids, errs)
			}
		}
	})
	if got, all := res.AllocedBytesPerOp(), int64(runs*size); got > all/4 {
		t.Errorf("a page of 5 allocated %d bytes; the results of every run are %d", got, all)
	}
}

func BenchmarkList(b *testing.B) {
	e := newNativeEnv(b)
	listSeed(b, e, 20000, 8<<10)
	for b.Loop() {
		listIDs(e, RunQuery{RunFilter: RunFilter{Limit: 200}})
	}
}
