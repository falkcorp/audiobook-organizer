// file: internal/plugins/metafetch/kinds_asin_backfill_books.go
// guid: 7c1e4b92-3d58-4f0a-b6e7-29a8d0c5f413

package metafetch

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
)

// asinBackfillBooksKind is the ASIN/ISBN follow-on a metadata apply starts for
// the books it left without one: asinBackfillCore over exactly those books.
//
// Why a second kind and not books.metafetch.asin-backfill itself: the queue's
// start is the books system actor's (no request in its context), and that actor
// can never hold the kinds' settings.manage Start (core:system.manage is
// AuthRequired). Core admits the module's own system actor past Start only from
// a reviewed origin, and the one a module start can take is the arrival of a
// Debounce kind (admitsSystemStart). Core refuses Debounce on a scheduled kind,
// and the library walk is scheduled, so the follow-on is its own unscheduled
// Debounce kind. A person's start of it still needs Start (settings.manage).
const asinBackfillBooksKind = tasks.Kind("books.metafetch.asin-backfill-books")

// ASINBackfillBooksKind is the kind the apply follow-on queue starts.
const ASINBackfillBooksKind = asinBackfillBooksKind

// asinBackfillBooksMaxSubjects caps one flushed run, as the books-side queue
// caps one start (maxASINBackfillRunIDs in internal/metafetch).
const asinBackfillBooksMaxSubjects = 500

// asinBackfillBooksHelp is the kind's help text.
const asinBackfillBooksHelp = "Searches Audible ONLY for the ASIN and ISBN of books a metadata apply left without one. " +
	"Started automatically after applies (the books are collected for a short window and checked in one run); " +
	"the nightly 'Backfill missing ASINs and ISBNs from Audible' walk covers the rest of the library."

// bookRef is the subject ref of one book.
func bookRef(id string) entity.Ref { return entity.Ref{Module: "books", Kind: "books", ID: id} }

// ASINBackfillBooksParams are the params of one start of the follow-on kind:
// the books as Debounce subjects.
func ASINBackfillBooksParams(bookIDs []string) json.RawMessage {
	refs := make([]entity.Ref, 0, len(bookIDs))
	for _, id := range bookIDs {
		if id != "" {
			refs = append(refs, bookRef(id))
		}
	}
	b, err := json.Marshal(tasks.DebounceParams{Subjects: refs})
	if err != nil {
		panic(fmt.Sprintf("metafetch: marshal ASIN follow-on params: %v", err)) // refs of strings cannot fail
	}
	return b
}

// asinBackfillBookIDs reads the book ids out of a flushed run's subjects.
// A subject that is not a book is skipped.
func asinBackfillBookIDs(subjects []entity.Ref) []string {
	ids := make([]string, 0, len(subjects))
	for _, s := range subjects {
		if s.Module == "books" && s.Kind == "books" && s.ID != "" {
			ids = append(ids, s.ID)
		}
	}
	return ids
}

// asinBackfillBooksNative is the follow-on kind. Live only: a Debounce start is
// held, and the run the flush starts is Live. It shares the walk's
// ConcurrencyKey and dispatch claim, so the two never run at once.
func (p *Plugin) asinBackfillBooksNative(d KindDeps, _ func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	// nil sched: core refuses a Schedule on a Debounce kind.
	c := kindCommon(asinBackfillBooksKind, nil)
	c.Title = "Backfill ASINs and ISBNs for just-applied books"
	c.Help = asinBackfillBooksHelp
	// A debounce flush is a system start, which core shows on the activity
	// timeline only. This run is the visible end of a person's metadata apply
	// ("found ASINs for 84 of 84 books"), so it stays in the bell beside the
	// apply instead of the Activity page's System section.
	c.Notify = tasks.NotifyAlert
	// The walk's write set (asinBackfillNative): the same body.
	c.Effects = tasks.Writes(res(bookres.Books, bookres.Authors, bookres.MetadataCache, bookres.Indexes, bookres.ProviderAnswers, bookres.ASINMisses, bookres.MetafetchBackfill)...).PerItem(res(bookres.Books, bookres.Indexes)...).
		WholeKindOf(reasonASINPointerDuringLookup, res(bookres.MetadataCache)...)
	c.Subjects = backfillSubjects
	// A run of book ids takes no checkpoint; a restart re-checks them all.
	c.Resume = tasks.ResumeFromZero
	c.Priority = tasks.PriorityLow
	c.ConcurrencyKey = tasks.Key("books." + asinBackfillOpID)
	c.Timeout = 2 * time.Hour
	c.NotWhile = []tasks.Kind{"books.catalog.harvest-authors", "books.identification.advance"}
	// The books-side queue already waits out a burst (30 s) before it starts
	// this kind, so core's window is its default; the hold only has to carry
	// the start past the permission check and across a restart.
	taskkit.SetDebounce(&c, &tasks.Debounce{MaxSubjects: asinBackfillBooksMaxSubjects})
	return tasks.Task(asinBackfillBooksKind, tasks.TaskSpec[tasks.DebounceParams, asinBackfillResult]{
		Common: c,
		Run: func(rc *tasks.RC, params tasks.DebounceParams) (asinBackfillResult, error) {
			ids := asinBackfillBookIDs(params.Subjects)
			if len(ids) == 0 {
				// Never fall through to asinBackfillCore with no book ids: that
				// is the whole-library walk.
				return asinBackfillResult{}, nil
			}
			if err := errNeed(asinBackfillBooksKind, "Store", d.Store != nil); err != nil {
				return asinBackfillResult{}, err
			}
			if err := errNeed(asinBackfillBooksKind, "NewAudible", d.NewAudible != nil); err != nil {
				return asinBackfillResult{}, err
			}
			if err := errNeed(asinBackfillBooksKind, "Covers", d.Covers != nil); err != nil {
				return asinBackfillResult{}, err
			}
			env := asinBackfillEnv{kindEnv: nativeEnv(rc), Store: d.Store, NewClient: d.NewAudible, Covers: d.Covers}
			if !env.Live {
				return asinBackfillResult{}, fmt.Errorf("%s: preview not supported; it is started live after an apply", asinBackfillBooksKind)
			}
			w, err := d.writerFor(asinBackfillBooksKind, rc)
			if err != nil {
				return asinBackfillResult{}, err
			}
			env.Writer = w
			zero := 0 // re-check now, whatever the no-match markers say
			return asinBackfillCore(rc.Context(), asinBackfillParams{BookIDs: ids, RetryAfterDays: &zero}, env)
		},
	})
}
