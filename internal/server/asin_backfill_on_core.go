// file: internal/server/asin_backfill_on_core.go
// version: 1.0.1
// guid: 4f8b2a63-1e95-4c7d-a0b6-58d3e2f9c174
// last-edited: 2026-12-06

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

// asinBackfillOnCore is the metafetch ASIN backfill queue's start and status
// over core runs (F5-18 step 4b): a flush starts one live
// books.metafetch.asin-backfill run for the collected books, and the queue
// holds its next flush while that run is still queued. HEAD's PostInit did
// both through HEAD's registry and op table.
type asinBackfillOnCore struct {
	client func() tasks.Client
}

func (a asinBackfillOnCore) start(ctx context.Context, bookIDs []string) (string, error) {
	return startLiveOnCore(ctx, a.client, metafetchplugin.ASINBackfillKind, metafetchplugin.ASINBackfillParams(bookIDs))
}

// startLiveOnCore starts one live run of kind with params through the
// module's task client and returns its run id: the follow-on starts HEAD's
// plugins made through registry.EnqueueOp (F5-18 step 4b).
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

// status is the run's state; core's "queued" is the status the queue holds on.
// Anything else (and an unreadable run) lets the queue start a new one, as
// HEAD's status did.
func (a asinBackfillOnCore) status(id string) (string, error) {
	c := a.client()
	if c == nil {
		return "", errNoTaskClientForASIN
	}
	v, err := c.Get(context.Background(), tasks.RunID(id))
	if err != nil {
		return "", err
	}
	return string(v.State), nil
}

// wireASINBackfillQueue hands the metafetch plugin the core-backed queue.
// Without the tasks flip's task client there is nothing to start, and the
// service keeps no queue (a metadata apply then only skips the enqueue).
func (s *Server) wireASINBackfillQueue(p *metafetchplugin.Plugin) {
	if p == nil || s.tasksOnCore == nil || s.taskClient == nil {
		return
	}
	a := asinBackfillOnCore{client: s.taskClient}
	p.WireASINBackfillQueue(a.start, a.status)
}
