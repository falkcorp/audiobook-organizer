// file: internal/books/events_flip.go
// guid: fc11d4b8-a4cc-4d24-ba44-d1e4ee0c7f7e

package books

import (
	"context"

	"github.com/falkcorp/audiobook-organizer/internal/books/topics"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/server"
	"github.com/falkcorp/mediacore/events"
	"github.com/falkcorp/mediacore/integrations/notify"
	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/tasks"
)

// Books' book events on core (F7-09 flip stage 4b). HEAD's plugin event bus,
// its webhook plugin and /api/v1/plugins are gone: books declares its twelve
// notifiable topics (topics.Specs, R10: seven have an emitter), its server
// announces through a topics.CorePublisher over Deps.Events and Deps.Notify,
// and the one in-process subscriber HEAD's bus had, dedup's check of a newly
// imported book, is a bus subscription. M6 migrated HEAD's webhook settings to
// core webhook instances and a notify rule, so deliveries go out in core's
// signed format.

// dedupOnImportSubscription is the subscription name of dedup's on-import
// check.
const dedupOnImportSubscription = "books.dedup-on-import"

// traceStuckRunSubscription is the subscription name of traceStuckRun.
const traceStuckRunSubscription = "books.trace-stuck-run"

// bookEventsPublisher is the server's publisher (server.WithBookEvents). It
// reads Deps.Events and Deps.Notify on every publish, because the kernel binds
// them after Register builds the server.
func bookEventsPublisher(r *module.Registrar) *topics.CorePublisher {
	return topics.NewCorePublisher(
		func() events.Scope { return r.Deps().Events },
		func() notify.Publisher { return r.Deps().Notify },
		logger.FromSlog(r.Deps().Log),
	)
}

// dedupOnImport is the subscription that runs dedup's check on every
// books.book.imported.v1 (HEAD's EventBookImported subscriber), over the
// server srv returns once it exists.
func dedupOnImport(srv func() *server.Server) events.Subscription {
	return events.On(topics.BookImported(), dedupOnImportSubscription,
		func(_ context.Context, e events.Envelope[topics.BookImportedV1]) {
			if s := srv(); s != nil {
				s.DedupOnImport(e.Payload.BookID)
			}
		})
}

// traceStuckRun is the subscription that saves a flight-recorder trace when
// core's watchdog ends a run that reported nothing for its progress timeout:
// the trace still holds what the process was doing while the run was stuck.
func traceStuckRun(trace func()) events.Subscription {
	return events.On(tasks.FinishedTopic(), traceStuckRunSubscription, onStuckRun(trace))
}

func onStuckRun(trace func()) events.Handler[tasks.RunPayload] {
	return func(_ context.Context, e events.Envelope[tasks.RunPayload]) {
		if e.Payload.Reason == tasks.ReasonWatchdog {
			trace()
		}
	}
}
