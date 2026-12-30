// file: internal/importer/dedup_on_import_test.go
// guid: 9b2e5d71-3c84-4a0f-8e16-d47a0c5f2b39

package importer

import (
	"context"
	"errors"
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart/taskstarttest"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/dedup/unified"
)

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

// runQueue works engine's check queue until the test ends.
func runQueue(t *testing.T, engine *dedup.Engine) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { engine.RunQueuedChecks(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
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
	client := &taskstarttest.Client{}
	is.SetStarter(taskstart.New(client.Provider()))

	resp, err := is.ImportFile(&ImportFileRequest{FilePath: path})
	if err != nil {
		t.Fatalf("import failed: %v", err)
	}

	want := `books.dedup.check-book live {"subjects":[{"type":"book","id":"` + resp.ID + `"}]}`
	if got := client.Lines(); len(got) != 1 || got[0] != want {
		t.Fatalf("starts = %q, want exactly %q", got, want)
	}
	select {
	case id := <-checked:
		t.Fatalf("CheckBook ran for %s in a goroutine; the scheduler path must replace it", id)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestImportFile_DedupFlagOff_QueuesTheCheckAndStartsNothing(t *testing.T) {
	withSupportedExt(t)
	withOnImportViaScheduler(t, false)
	dir, path := stageFixture(t)

	var rows []*database.BookFile
	is := NewImportService(importStore(t, dir, &rows))
	engine, checked := checkBookProbe(t)
	is.SetDedupEngine(engine)
	client := &taskstarttest.Client{}
	is.SetStarter(taskstart.New(client.Provider()))

	resp, err := is.ImportFile(&ImportFileRequest{FilePath: path})
	if err != nil {
		t.Fatalf("import failed: %v", err)
	}
	select {
	case id := <-checked:
		t.Fatalf("the import checked %s itself; it must only queue the check", id)
	case <-time.After(100 * time.Millisecond):
	}

	runQueue(t, engine)
	select {
	case id := <-checked:
		if id != resp.ID {
			t.Fatalf("CheckBook ran for %s, want %s", id, resp.ID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("CheckBook never ran: the import did not queue the check")
	}
	if got := client.Lines(); len(got) != 0 {
		t.Fatalf("starts = %q, want none with the flag off", got)
	}
}
