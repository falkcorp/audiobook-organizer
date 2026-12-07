// file: internal/plugins/metafetch/register.go
// version: 1.4.4
// guid: 7a2f9c1d-4e63-4b80-9c15-6d0e1f2a3b40
// last-edited: 2026-12-07

// Service registry registration for the metafetch plugin (INIT-3-T1): a
// ServiceDefs func whose ServiceDef's Build returns the constructed *Plugin (or
// a typed-nil when a required dependency is unavailable). The server wires the
// ASIN backfill queue to core runs (WireASINBackfillQueue); HEAD's PostInit,
// which registered op-defs with HEAD's registry and enqueued through it, went
// at the tasks flip (F5-18 step 4b).

package metafetch

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/falkcorp/audiobook-organizer/internal/logger"

	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/serviceregistry"
)

// ServiceDefs returns this package's service definitions for the composition
// root's one explicit list (06 §6.11.1 step 3).
func ServiceDefs() []serviceregistry.ServiceDef {
	return []serviceregistry.ServiceDef{
		{
			Name:   "metafetchplugin",
			Needs:  []string{serviceregistry.KeyStore, serviceregistry.KeyMetaFetch},
			Groups: []string{"plugins"},
			Build: func(c *serviceregistry.Container) (any, error) {
				store := serviceregistry.Get[pluginStore](c, serviceregistry.KeyStore)
				mfs, _ := serviceregistry.TryGet[*metafetch.Service](c, serviceregistry.KeyMetaFetch)
				if store == nil || mfs == nil {
					return (*Plugin)(nil), nil
				}
				return New(store, mfs), nil
			},
		},
	}
}

var registerLog = logger.New("metafetch.plugin")

// WireASINBackfillQueue gives the metafetch service its ASIN backfill queue:
// a metadata apply adds the book, and the queue starts one
// books.metafetch.asin-backfill run for the books it collected (start), unless
// the run it started last is still queued (status reports "queued"). A store
// that can delete raw keys also gets each added book's no-match markers
// cleared, so the next scheduled walk looks at it again. Safe on a nil plugin
// or one without a metafetch service.
func (p *Plugin) WireASINBackfillQueue(start metafetch.ASINBackfillEnqueueFunc, status metafetch.ASINBackfillStatusFunc) {
	if p == nil || p.mfs == nil {
		return
	}
	var clearMarkers metafetch.ASINBackfillClearFunc
	if st, ok := p.store.(markerStore); ok && st != nil {
		clearMarkers = func(bookID string) { clearBackfillMarkers(st, bookID) }
	} else {
		registerLog.Warn("store cannot delete raw keys; a metadata apply will not clear asin-backfill no-match markers")
	}
	p.mfs.SetASINBackfillQueue(metafetch.NewASINBackfillQueue(start, status, clearMarkers, 0))
}

// ASINBackfillParams are the params of the books.metafetch.asin-backfill run
// the queue starts: the collected books, re-checked now whatever their
// no-match markers say.
func ASINBackfillParams(bookIDs []string) json.RawMessage {
	zero := 0
	b, err := json.Marshal(asinBackfillNativeParams{BookIDs: bookIDs, RetryAfterDays: &zero})
	if err != nil {
		panic(fmt.Sprintf("metafetch: marshal ASIN backfill params: %v", err)) // strings and an int cannot fail
	}
	return b
}

// ASINBackfillKind is the native kind the queue starts.
const ASINBackfillKind = asinBackfillKind

// Shutdown reaches the queue only through Container.Stop's Stopper check.
var _ serviceregistry.Stopper = (*Plugin)(nil)

// Stop stops the backfill queue on container shutdown. It is a backstop:
// the server stops the queue itself before draining the op registry
// (Server.stopASINBackfillQueue), because Container.Stop runs after the
// registry is already shut down. Queue.Stop is idempotent, so the second
// call is a no-op. Safe on a nil plugin (Build returns a typed nil when deps
// are missing).
func (p *Plugin) Stop(_ context.Context) error {
	if p == nil || p.mfs == nil {
		return nil
	}
	p.mfs.ASINBackfillQueue().Stop()
	return nil
}

// markerStore reads and deletes the op's raw no-match markers.
type markerStore interface {
	GetRaw(key string) ([]byte, error)
	DeleteRaw(key string) error
}

// clearBackfillMarkers deletes the book's ASIN and ISBN no-match markers.
// Called when a metadata apply queues the book: its metadata just changed, so
// an older "Audible has no match" verdict no longer holds, and with the
// markers gone the scheduled full walk re-checks the book even if the
// in-memory queue is lost to a restart. Only a marker that exists (or could
// not be read) is deleted, since the delete is a synced write. A failure is logged; the marker then just
// waits out its retry window.
func clearBackfillMarkers(st markerStore, bookID string) {
	for _, key := range []string{asinMissKey(bookID), isbnMissKey(bookID)} {
		// A read error falls through to the delete: absent is not proven.
		if raw, err := st.GetRaw(key); err == nil && len(raw) == 0 {
			continue
		}
		if err := st.DeleteRaw(key); err != nil {
			registerLog.Warn("clearing asin-backfill marker %s failed: %s",
				logger.SanitizeLogValue(key), logger.SanitizeLogValue(err.Error()))
		}
	}
}
