// file: internal/server/asin_backfill_on_core.go
// guid: 4f8b2a63-1e95-4c7d-a0b6-58d3e2f9c174

package server

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/falkcorp/mediacore/tasks"

	dedupplugin "github.com/falkcorp/audiobook-organizer/internal/plugins/dedup"
	metafetchplugin "github.com/falkcorp/audiobook-organizer/internal/plugins/metafetch"
)

// errNoTaskClientForASIN is a follow-on start's error when the module's task
// client is not up yet (the ASIN queue retries on its next flush).
var errNoTaskClientForASIN = errors.New("server: the module's task client is not available")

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
	c := a.client()
	if c == nil {
		return "", errNoTaskClientForASIN
	}
	ref, err := c.Start(ctx, metafetchplugin.ASINBackfillBooksKind, tasks.StartRequest{
		Mode:    tasks.ModeRequestLive,
		Params:  metafetchplugin.ASINBackfillBooksParams(bookIDs),
		Trigger: tasks.TriggerManual,
	})
	if err != nil {
		return "", err
	}
	return string(ref.ID), nil
}

// waiting reports whether a run of the follow-on kind is queued (the
// executor's flush enqueued it and it has not started, e.g. behind the
// nightly walk that shares its ConcurrencyKey).
func (a asinBackfillOnCore) waiting() (bool, error) {
	c := a.client()
	if c == nil {
		return false, errNoTaskClientForASIN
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

// startLiveOnCore starts one live run of kind with params through the
// module's task client and returns its run id: the follow-on starts HEAD's
// plugins made through registry.EnqueueOp (F5-18 step 4b). Only a start made
// inside a request acts as that request's person; one made from a background
// goroutine is the books system actor's and passes only for a kind core lets
// that actor start (see asinBackfillOnCore).
func startLiveOnCore(ctx context.Context, client func() tasks.Client, kind tasks.Kind, params json.RawMessage) (string, error) {
	c := client()
	if c == nil {
		return "", errNoTaskClientForASIN
	}
	ref, err := c.Start(ctx, kind, tasks.StartRequest{
		Mode:    tasks.ModeRequestLive,
		Params:  params,
		Trigger: tasks.TriggerManual,
	})
	if err != nil {
		return "", err
	}
	return string(ref.ID), nil
}

// wireDedupRescoreStarter lets a dedup.signals save start its live
// books.dedup.rescore re-band on core (HEAD: the plugin's registry EnqueueOp).
func (s *Server) wireDedupRescoreStarter(p *dedupplugin.Plugin) {
	if p == nil || s.tasksOnCore == nil || s.taskClient == nil {
		return
	}
	client := s.taskClient
	p.SetRescoreStarter(func(ctx context.Context, params json.RawMessage) (string, error) {
		return startLiveOnCore(ctx, client, dedupplugin.RescoreKind, params)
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
