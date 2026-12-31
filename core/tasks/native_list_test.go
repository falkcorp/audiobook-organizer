// file: core/tasks/native_list_test.go
// guid: 54b0ffa0-d35a-4993-9eb0-fb450c5516cc

package tasks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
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
			rec := RunRecord{Result: result,
				ID: RunID(fmt.Sprintf("run-%06d", i)), Kind: "gotham.patrol", State: StateSucceeded,
				Created: at, Started: at, Finished: at.Add(time.Second)}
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
		page, errs := listIDs(e, RunQuery{After: after, Limit: 10})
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

// TestList_EndedSinceReadsOnlyItsWindow: a run that ended before the bound is
// not read at all, so a list of the runs since yesterday costs the same however
// long the history is. The rows before it are made unreadable here: reading
// one would report it.
func TestList_EndedSinceReadsOnlyItsWindow(t *testing.T) {
	e := newNativeEnv(t)
	ids := listSeed(t, e, 40, 8)
	rec, err := e.runs.Get(t.Context(), ids[2])
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids[3:] {
		key := taskstore.RunKey(string(id))
		raw, found, err := e.runs.st.Get(t.Context(), key)
		if err != nil || !found {
			t.Fatal(found, err)
		}
		if err := e.commit(t, func(b *storage.Batch) error {
			return errors.Join(e.runs.st.ExpectValue(b, key, raw), e.runs.st.Set(b, key, []byte("{")))
		}); err != nil {
			t.Fatal(err)
		}
	}
	for name, q := range map[string]RunQuery{
		"every run": {RunFilter: RunFilter{EndedSince: rec.Finished}},
		"by kind":   {Kinds: []Kind{"gotham.patrol"}, RunFilter: RunFilter{EndedSince: rec.Finished}},
		"by state":  {RunFilter: RunFilter{States: []RunState{StateSucceeded}, EndedSince: rec.Finished}},
	} {
		if got, errs := listIDs(e, q); !slices.Equal(got, ids[:3]) || len(errs) > 0 {
			t.Errorf("%s: List = %v, %v, want %v", name, got, errs, ids[:3])
		}
	}
}

// TestDecodeHead_LeavesTheResultUnread: List decodes a head for every stored
// run, so a head must not cost the run's result. When it did, one request on a
// long history took 0.5 GB. The decode alone is measured, on one large value:
// List's own allocations include the storage engine's, which vary by run.
func TestDecodeHead_LeavesTheResultUnread(t *testing.T) {
	const size = 8 << 20
	rec := RunRecord{Result: json.RawMessage(`"` + string(bytes.Repeat([]byte("x"), size)) + `"`)}
	rec.ID, rec.Kind, rec.State, rec.Parent = "run-1", "gotham.patrol", StateSucceeded, "run-0"
	rec.Created = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	raw, err := encodeValue(rec)
	if err != nil {
		t.Fatal(err)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	h, err := decodeHead("run-1", raw)
	runtime.ReadMemStats(&after)
	if err != nil || h != headOf(rec) {
		t.Fatalf("decodeHead = %+v, %v, want %+v", h, err, headOf(rec))
	}
	if got := after.TotalAlloc - before.TotalAlloc; got > size/4 {
		t.Errorf("decoding a head allocated %d bytes; the result it skips is %d", got, size)
	}
}

func BenchmarkList(b *testing.B) {
	e := newNativeEnv(b)
	listSeed(b, e, 20000, 8<<10)
	for b.Loop() {
		listIDs(e, RunQuery{Limit: 200})
	}
}
