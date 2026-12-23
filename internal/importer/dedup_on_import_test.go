// file: internal/importer/dedup_on_import_test.go
// guid: 9b2e5d71-3c84-4a0f-8e16-d47a0c5f2b39

package importer

import (
	"context"
	"encoding/json"
	"errors"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/dedup/unified"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

type enqueueCall struct {
	defID  string
	params string
}

type recordingRegistry struct {
	mu    sync.Mutex
	calls []enqueueCall
}

func (f *recordingRegistry) RegisterOp(sdk.OperationDef) error { return nil }

func (f *recordingRegistry) EnqueueOp(_ context.Context, defID string, params any, _ ...sdk.EnqueueOption) (string, error) {
	raw, _ := json.Marshal(params)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, enqueueCall{defID: defID, params: string(raw)})
	return "", nil
}

func (f *recordingRegistry) snapshot() []enqueueCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]enqueueCall(nil), f.calls...)
}

// checkBookProbe returns a dedup engine whose CheckBook reports each book ID
// it is asked about on the returned channel and then stops.
func checkBookProbe(t *testing.T) (*dedup.Engine, <-chan string) {
	t.Helper()
	checked := make(chan string, 4)
	store := &database.MockStore{
		GetBookByIDFunc: func(id string) (*database.Book, error) {
			checked <- id
			return nil, errors.New("probe: stop here")
		},
	}
	engine, err := dedup.NewEngine(nil, store, nil, nil, nil, unified.DefaultScoreConfig())
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	return engine, checked
}

func withOnImportViaScheduler(t *testing.T, on bool) {
	t.Helper()
	prev := config.Get().Dedup.OnImportViaScheduler
	config.SetForTest(func(c *config.Config) { c.Dedup.OnImportViaScheduler = on })
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { c.Dedup.OnImportViaScheduler = prev }) })
}

func TestImportFile_DedupViaScheduler_EnqueuesOpAndStartsNoGoroutine(t *testing.T) {
	withSupportedExt(t)
	withOnImportViaScheduler(t, true)
	dir, path := stageFixture(t)

	var rows []*database.BookFile
	is := NewImportService(importStore(t, dir, &rows))
	engine, checked := checkBookProbe(t)
	is.SetDedupEngine(engine)
	reg := &recordingRegistry{}
	is.SetRegistry(reg)

	resp, err := is.ImportFile(context.Background(), &ImportFileRequest{FilePath: path})
	if err != nil {
		t.Fatalf("import failed: %v", err)
	}

	calls := reg.snapshot()
	want := enqueueCall{defID: "dedup.check-book", params: `{"book_id":"` + resp.ID + `"}`}
	if len(calls) != 1 || calls[0] != want {
		t.Fatalf("enqueue calls = %+v, want exactly [%+v]", calls, want)
	}
	select {
	case id := <-checked:
		t.Fatalf("CheckBook ran for %s in a goroutine; the scheduler path must replace it", id)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestImportFile_DedupFlagOff_ChecksAndEnqueuesNothing(t *testing.T) {
	withSupportedExt(t)
	withOnImportViaScheduler(t, false)
	dir, path := stageFixture(t)

	var rows []*database.BookFile
	is := NewImportService(importStore(t, dir, &rows))
	engine, checked := checkBookProbe(t)
	is.SetDedupEngine(engine)
	reg := &recordingRegistry{}
	is.SetRegistry(reg)

	resp, err := is.ImportFile(context.Background(), &ImportFileRequest{FilePath: path})
	if err != nil {
		t.Fatalf("import failed: %v", err)
	}

	select {
	case id := <-checked:
		if id != resp.ID {
			t.Fatalf("CheckBook ran for %s, want %s", id, resp.ID)
		}
	default:
		t.Fatal("ImportFile returned before CheckBook ran")
	}
	if calls := reg.snapshot(); len(calls) != 0 {
		t.Fatalf("enqueue calls = %+v, want none with the flag off", calls)
	}
}

// blockingCheckEngine returns a dedup engine whose CheckBook signals entered,
// waits for release and then fails.
func blockingCheckEngine(t *testing.T, entered chan<- struct{}, release <-chan struct{}) *dedup.Engine {
	t.Helper()
	engine, err := dedup.NewEngine(nil, &database.MockStore{
		GetBookByIDFunc: func(string) (*database.Book, error) {
			entered <- struct{}{}
			<-release
			return nil, errors.New("probe: stop here")
		},
	}, nil, nil, nil, unified.DefaultScoreConfig())
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	return engine
}

// requireNoCheckBookGoroutine fails when any goroutine is still in CheckBook.
func requireNoCheckBookGoroutine(t *testing.T) {
	t.Helper()
	buf := make([]byte, 1<<20)
	if stacks := string(buf[:runtime.Stack(buf, true)]); strings.Contains(stacks, "dedup.(*Engine).CheckBook") {
		t.Fatalf("a goroutine is still in CheckBook:\n%s", stacks)
	}
}

// The dedup check is part of the import call: ImportFile does not return while
// CheckBook runs, leaves no goroutine behind, and a failed check does not fail
// the import.
func TestImportFile_DedupCheckEndsBeforeImportReturns(t *testing.T) {
	withSupportedExt(t)
	withOnImportViaScheduler(t, false)
	dir, path := stageFixture(t)

	var rows []*database.BookFile
	is := NewImportService(importStore(t, dir, &rows))
	entered, release := make(chan struct{}, 1), make(chan struct{})
	is.SetDedupEngine(blockingCheckEngine(t, entered, release))

	done := make(chan error, 1)
	go func() {
		_, err := is.ImportFile(context.Background(), &ImportFileRequest{FilePath: path})
		done <- err
	}()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("CheckBook never ran")
	}
	select {
	case err := <-done:
		close(release)
		t.Fatalf("ImportFile returned (%v) while CheckBook was still running", err)
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("a failed dedup check must not fail the import: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ImportFile did not return after CheckBook ended")
	}
	requireNoCheckBookGoroutine(t)
}

// The check runs on the caller's context: a cancelled one stops it before it
// reads the store, and the stored book is still reported.
func TestImportFile_DedupCheckHonorsCallerContext(t *testing.T) {
	withSupportedExt(t)
	withOnImportViaScheduler(t, false)
	dir, path := stageFixture(t)

	var rows []*database.BookFile
	is := NewImportService(importStore(t, dir, &rows))
	engine, checked := checkBookProbe(t)
	is.SetDedupEngine(engine)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := is.ImportFile(ctx, &ImportFileRequest{FilePath: path}); err != nil {
		t.Fatalf("import failed: %v", err)
	}
	select {
	case id := <-checked:
		t.Fatalf("CheckBook read %s on a cancelled context", id)
	default:
	}
	requireNoCheckBookGoroutine(t)
}
