// file: internal/books/tasks_flip.go
// version: 0.3.0
// guid: d1c0d49d-2451-48b9-8aa2-497d4bc34467
// last-edited: 2026-12-06

package books

import (
	"fmt"

	"github.com/falkcorp/mediacore/outbox"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	"github.com/falkcorp/audiobook-organizer/internal/opsmetrics"
)

// ABO's tasks flip (F5-18) is ONE decision, tasksFlipOn, and everything the flip
// changes in this package reads it: the manifest (books.level-3, M4 and M5 in
// the cutover list, the retired ops-family and syslog: claims), the retirement
// of HEAD's ops recorder (Register), the kernel's tasks switch
// (app.Options.TasksBoot) and books' task registrations. They are tied to one
// predicate for the reason the identity flip's are (identity_flip.go): core's
// executor without M4 runs over an empty run table and HEAD's history is lost to
// it; M4 without core's executor retires HEAD's run rows while HEAD's engine
// still writes them.
//
// The tasks flip is built over the identity flip (cutover.NewFlip refuses Tasks
// without Identity), which has been on for good since F4-08 B10g.
//
// The F5-18 switch commit turned the predicate on for good, as B10g did for
// identity: there is no selector and no state behind it, so every consumer sees
// the flip on in production and in every test alike. The predicate stays a
// function, and its consumers keep their branches, until step 4 deletes HEAD's
// engine and the plumbing with it (internal/arch tasks_flip_dark_test.go pins
// its body and the one TasksBoot forward).

// tasksFlipOn reports whether this build runs ABO's tasks on core's executor:
// always, since the F5-18 switch commit.
func tasksFlipOn() bool { return true }

// init retires HEAD's ops recorder for every process that links books. With the
// flip on for good, core's executor owns the audiobook_organizer_ops_* families
// in every process, so the recorder must never claim them; retiring at package
// init is ahead of every Default caller (they all avoid init, see
// repairs/guards.go and maintenance/retired_versions_fixer.go), where Register's
// own Retire depended on nothing in the process having built a registry before
// the first boot. Register still calls Retire, which is then a no-op, so a late
// claim stays a boot error. A failure here means an init somewhere called
// Default: fail loudly rather than serve half-owned families.
func init() {
	if err := opsmetrics.Retire(); err != nil {
		panic(fmt.Sprintf("books: retire HEAD's ops metrics for the tasks flip: %v", err))
	}
}

// relocationFollowUpOn reports whether books runs the durable relocation
// follow-up (F6-03): the outbox consumer that starts books.deluge.path-update
// and the staging that feeds it. The consumer starts a task run, so it exists
// only where that kind is registered, which is the tasks flip; the identity flip
// supplies the outbox and the catalog topic. One predicate gates the manifest's
// consumer name, the consumer's registration and the store's staging, so none
// can be wired without the others (a message staged for no consumer waits for
// one, and a consumer without its kind dead-letters every message).
func relocationFollowUpOn() bool { return identityOn() && tasksFlipOn() }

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
// construction, and the organize request's two Deluge arms read it as such: the
// request's direct NotifyDelugeAfterOrganize runs when this installed nothing
// (the tasks switch is off), and does not run when it did
// (organizer.Service.StagesRelocationFollowUp, which asks the store). It reports
// whether it installed.
func installRelocationOutbox(store relocationOutboxSetter, out outbox.Writer) bool {
	if !relocationFollowUpOn() || out == (outbox.Writer{}) {
		return false
	}
	store.SetRelocationOutbox(out)
	return true
}
