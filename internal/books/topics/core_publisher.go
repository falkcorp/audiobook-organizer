// file: internal/books/topics/core_publisher.go
// guid: 059a2c6e-9902-465b-a13b-8e92fd583847

package topics

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"

	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/events"
	"github.com/falkcorp/mediacore/integrations/notify"
)

// CorePublisher is books' Publisher since the F7-09 flip: each announcement is
// published on books' events scope (Deps.Events), so in-process subscribers such
// as dedup's on-import check hear it, and handed to Deps.Notify, so the webhook
// and email rules M6 migrated deliver it in core's signed format.
//
// A publish is fire-and-forget, as HEAD's plugin bus was: the bus never blocks
// and never fails, and a notify refusal is logged, never returned. The notify
// publish writes its own batch (b == nil, scope D C4): the publish sites fire
// after the store write they announce, with no batch in scope.
//
// The handles are read on every publish, through funcs, because the kernel
// binds Deps.Events and Deps.Notify after books builds its server.
type CorePublisher struct {
	events func() events.Scope
	notify func() notify.Publisher
	log    Warner
}

var _ Publisher = (*CorePublisher)(nil)

// NewCorePublisher is a CorePublisher over books' events scope and notify
// publisher. Either func may be nil, or return the zero Scope or a nil
// Publisher: that half then publishes nothing. log nil logs nothing; the
// callers pass internal/logger's (logger.FromSlog), which keeps the
// log-injection barrier without this layer-0 package importing it.
func NewCorePublisher(ev func() events.Scope, n func() notify.Publisher, log Warner) *CorePublisher {
	if log == nil {
		log = noWarn{}
	}
	return &CorePublisher{events: ev, notify: n, log: log}
}

// BookImported implements Publisher.
func (p *CorePublisher) BookImported(ctx context.Context, v BookImportedV1) {
	publish(p, ctx, BookImported(), "Book imported", v.BookID, v)
}

// BookDeleted implements Publisher.
func (p *CorePublisher) BookDeleted(ctx context.Context, v BookDeletedV1) {
	publish(p, ctx, BookDeleted(), "Book deleted", v.BookID, v)
}

// MetadataAppliedEvent implements Publisher.
func (p *CorePublisher) MetadataAppliedEvent(ctx context.Context, v MetadataAppliedV1) {
	publish(p, ctx, MetadataApplied(), "Metadata applied", v.BookID, v)
}

// FileOrganized implements Publisher.
func (p *CorePublisher) FileOrganized(ctx context.Context, v FileOrganizedV1) {
	publish(p, ctx, FileOrganized(), "File organized", v.BookID, v)
}

// DedupMerged implements Publisher. The entity is EntityAID, the book HEAD
// keyed the event by.
func (p *CorePublisher) DedupMerged(ctx context.Context, v DedupMergedV1) {
	publish(p, ctx, DedupMerged(), "Duplicates merged", v.EntityAID, v)
}

// BookQuarantined implements Publisher.
func (p *CorePublisher) BookQuarantined(ctx context.Context, v BookQuarantinedV1) {
	publish(p, ctx, BookQuarantined(), "Book quarantined", v.BookID, v)
}

// BookUnquarantined implements Publisher.
func (p *CorePublisher) BookUnquarantined(ctx context.Context, v BookUnquarantinedV1) {
	publish(p, ctx, BookUnquarantined(), "Book released from quarantine", v.BookID, v)
}

// publish announces payload on the bus under key bookID, then hands the
// notification to notify. A nil receiver publishes nothing.
func publish[T any](p *CorePublisher, ctx context.Context, t events.Topic[T], title, bookID string, payload T) {
	if p == nil {
		return
	}
	if p.events != nil {
		events.Publish(p.events(), ctx, t, bookID, payload)
	}
	if p.notify == nil {
		return
	}
	n := p.notify()
	if n == nil {
		return
	}
	fields, err := Fields(payload)
	if err != nil {
		p.log.Warn("books: notification fields for %s: %v", t.Name(), err)
		return
	}
	note := notify.Notification{Topic: t.Name(), Title: title, Fields: fields}
	if bookID != "" {
		note.Entity = &entity.Ref{Module: Module, Kind: "books", ID: bookID}
	}
	if err := n.Publish(ctx, nil, note); err != nil {
		p.log.Warn("books: notify publish of %s for book %s: %v", t.Name(), bookID, err)
	}
}

// Fields is a payload's notification fields: each JSON field of the payload as
// a string, keyed by its JSON name. A string stays as it is, a number or a
// bool is its JSON text, and a field the payload omits (omitempty) is absent,
// so a webhook receiver reads the keys HEAD's event Data carried.
func Fields(payload any) (map[string]string, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("encode the payload: %w", err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("the payload is not a JSON object: %w", err)
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make(map[string]string, len(m))
	for _, k := range keys {
		v := m[k]
		var s string
		if err := json.Unmarshal(v, &s); err == nil {
			out[k] = s
			continue
		}
		out[k] = string(v)
	}
	return out, nil
}

// Warner is the publisher's log: a printf-style warning, as
// *logger.StandardLogger has.
type Warner interface {
	Warn(format string, args ...any)
}

type noWarn struct{}

func (noWarn) Warn(string, ...any) {}
