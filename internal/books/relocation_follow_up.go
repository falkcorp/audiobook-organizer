// file: internal/books/relocation_follow_up.go
// guid: d1c0d49d-2451-48b9-8aa2-497d4bc34467

package books

import (
	"github.com/falkcorp/mediacore/outbox"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
)

// relocationFollowUpOn reports whether books runs the durable relocation
// follow-up (F6-03): the outbox consumer that starts books.deluge.path-update
// and the staging that feeds it. The identity flip
// supplies the outbox and the catalog topic. One predicate gates the manifest's
// consumer name, the consumer's registration and the store's staging, so none
// can be wired without the others (a message staged for no consumer waits for
// one, and a consumer without its kind dead-letters every message).
func relocationFollowUpOn() bool { return identityOn() }

// requireRelocationWiring is Register's boot check for the follow-up: with it
// wired (relocationFollowUpOn) the store must have the relocation outbox
// installed, or an organized copy would stage nothing and its torrents would
// never move (audiobooks.RequireRelocationOutbox). Unwired, nothing is asked.
func requireRelocationWiring(store any) error {
	if !relocationFollowUpOn() {
		return nil
	}
	return audiobooks.RequireRelocationOutbox(store)
}

// relocationOutboxSetter is the one method installRelocationOutbox calls on the
// store (*database.PebbleStore).
type relocationOutboxSetter interface{ SetRelocationOutbox(outbox.Writer) }

// installRelocationOutbox is Register's one install of the relocation outbox:
// the organized copy of a single-book organize (CreateBookWithRelocation) stages
// books.book.relocated.v1 in the batch that creates the copy, and no other write
// stages it. It installs only while the consumer that delivers the message is
// registered (relocationFollowUpOn): a message staged for no consumer would wait
// for one, and the follow-up would not run.
//
// That makes "the store has a relocation outbox" the follow-up's predicate by
// construction: it is the organize
// copy's only Deluge arm, so Register refuses a boot that installed nothing
// (requireRelocationWiring). It reports whether it installed.
func installRelocationOutbox(store relocationOutboxSetter, out outbox.Writer) bool {
	if !relocationFollowUpOn() || out == (outbox.Writer{}) {
		return false
	}
	store.SetRelocationOutbox(out)
	return true
}
