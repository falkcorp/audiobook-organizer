// file: internal/server/asin_backfill_on_core.go
// guid: 4f8b2a63-1e95-4c7d-a0b6-58d3e2f9c174

package server

import (
	"context"
	"encoding/json"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart"
	dedupplugin "github.com/falkcorp/audiobook-organizer/internal/plugins/dedup"
	metafetchplugin "github.com/falkcorp/audiobook-organizer/internal/plugins/metafetch"
)

// asinBackfillOnCore is the metafetch ASIN backfill queue's start and its
// "is one still waiting" check over core runs. A flush starts the
// books.metafetch.asin-backfill-books follow-on for the collected books; core
// holds that start (a Debounce kind) and its flush enqueues the run. The queue
// holds its next flush while a run of the kind is still queued.
//
// It is not the walk kind (books.metafetch.asin-backfill): this start carries
// no request, so it is the books system actor's, which can never hold the
// kinds' settings.manage Start. Core admits that actor only on the arrival of a
// Debounce kind (2026-12-17 prod: "actor not permitted ... start requirement").
type asinBackfillOnCore struct {
	client func() tasks.Client
}

// start returns no run id: a held start makes none (RunRef.Debounced).
func (a asinBackfillOnCore) start(ctx context.Context, bookIDs []string) (string, error) {
	return taskstart.New(a.client).Start(ctx, taskstart.Request{
		Kind: metafetchplugin.ASINBackfillBooksKind, Params: metafetchplugin.ASINBackfillBooksParams(bookIDs),
	})
}

// waiting reports whether a run of the follow-on kind is queued (the
// executor's flush enqueued it and it has not started, e.g. behind the
// nightly walk that shares its ConcurrencyKey).
func (a asinBackfillOnCore) waiting() (bool, error) {
	c := a.client()
	if c == nil {
		return false, taskstart.ErrNoClient
	}
	q := tasks.RunQuery{Kinds: []tasks.Kind{metafetchplugin.ASINBackfillBooksKind}}
	q.States = []tasks.RunState{tasks.StateQueued}
	q.Limit = 1
	for _, err := range c.Runs(context.Background(), q) {
		if err != nil {
			return false, err
		}
		return true, nil
	}
	return false, nil
}

// wireDedupRescoreStarter lets a dedup.signals save start its live
// books.dedup.rescore re-band on core (HEAD: the plugin's registry EnqueueOp).
func (s *Server) wireDedupRescoreStarter(p *dedupplugin.Plugin) {
	if p == nil || s.tasksOnCore == nil || s.taskClient == nil {
		return
	}
	start := taskstart.New(s.taskClient)
	p.SetRescoreStarter(func(ctx context.Context, params json.RawMessage) (string, error) {
		return start.Start(ctx, taskstart.Request{Kind: dedupplugin.RescoreKind, Params: params})
	})
}

// wireASINBackfillQueue hands the metafetch plugin the core-backed queue.
// Without the tasks flip's task client there is nothing to start, and the
// service keeps no queue (a metadata apply then only skips the enqueue).
func (s *Server) wireASINBackfillQueue(p *metafetchplugin.Plugin) {
	if p == nil || s.tasksOnCore == nil || s.taskClient == nil {
		return
	}
	a := asinBackfillOnCore{client: s.taskClient}
	p.WireASINBackfillQueue(a.start, a.waiting)
}
