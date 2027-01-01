// file: internal/server/dedup_on_import_test.go
// guid: 4a8d1e6c-7b25-4f93-a0c2-5e9b3d7f1c48

package server

import (
	"context"
	"errors"
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart/taskstarttest"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/dedup/unified"
)

// dedupProbeEngine returns an engine whose CheckBook reports each book ID on
// the channel and stops at the first store read.
func dedupProbeEngine(t *testing.T) (*dedup.Engine, <-chan string) {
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

func setOnImportViaScheduler(t *testing.T, on bool) {
	t.Helper()
	prev := config.Get().Dedup.OnImportViaScheduler
	config.SetForTest(func(c *config.Config) { c.Dedup.OnImportViaScheduler = on })
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { c.Dedup.OnImportViaScheduler = prev }) })
}

func TestFireDedupOnImport_ViaScheduler_EnqueuesOpAndStartsNoGoroutine(t *testing.T) {
	setOnImportViaScheduler(t, true)
	engine, checked := dedupProbeEngine(t)
	client := &taskstarttest.Client{}
	s := &Server{dedupEngine: engine, taskClient: client.Provider(), bgCtx: t.Context()}

	s.fireDedupOnImport("book-1")

	if running := s.bgWG.Running(); len(running) != 0 {
		t.Fatalf("background goroutines started: %v", running)
	}
	if got := client.Lines(); len(got) != 1 || got[0] != `books.dedup.check-book live {"subjects":[{"type":"book","id":"book-1"}]}` {
		t.Fatalf("starts = %q, want one check of book-1", got)
	}
	select {
	case id := <-checked:
		t.Fatalf("CheckBook ran directly for %s; the op must replace the goroutine", id)
	default:
	}
}

func TestFireDedupOnImport_FlagOff_QueuesTheCheckAndAStopWaitsForIt(t *testing.T) {
	setOnImportViaScheduler(t, false)
	started, release := make(chan string, 1), make(chan struct{})
	engine, err := dedup.NewEngine(nil, &database.MockStore{
		GetBookByIDFunc: func(id string) (*database.Book, error) {
			started <- id
			<-release
			return nil, errors.New("probe: stop here")
		},
	}, nil, nil, nil, unified.DefaultScoreConfig())
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	client := &taskstarttest.Client{}
	ctx, cancel := context.WithCancel(t.Context())
	s := &Server{dedupEngine: engine, taskClient: client.Provider(), bgCtx: ctx}

	s.fireDedupOnImport("book-1")
	if running := s.bgWG.Running(); len(running) != 0 {
		t.Fatalf("queueing a check started %v", running)
	}
	s.startDedupCheckQueue()
	select {
	case id := <-started:
		if id != "book-1" {
			t.Fatalf("checked %s, want book-1", id)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the queued check never ran")
	}

	cancel() // what a stop does, before it waits for bgWG
	stopped := make(chan struct{})
	go func() { s.bgWG.Wait(); close(stopped) }()
	select {
	case <-stopped:
		t.Fatal("the stop did not wait for the running check")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("the stop still waits after the check returned")
	}
	if got := client.Lines(); len(got) != 0 {
		t.Fatalf("starts = %q with the flag off", got)
	}
}
