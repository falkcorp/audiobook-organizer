// file: internal/plugins/dedup/kinds_check_book.go
// guid: fcefd0b1-4cec-489d-aba9-81a548d109ee

package dedup

import (
	"context"
	"encoding/json"

	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	dedupengine "github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
)

// The native dedup.check-book kind (F5-18, on core's Debounce.Requires). It is the
// only definition with Requires and Batchable at HEAD. A start of it holds each
// book it names until the window ends and the book's signature is set; the flush
// then enqueues one run over the books that are ready.

// checkBookKind is rule R3's native kind for dedup.check-book. The cutover's kind
// map (books/kindrename) names the same string.
const checkBookKind = dedupengine.CheckBookKind

// checkBookRequirementName is Debounce.Requires.Name of the kind: HEAD's
// {ReqFieldSet, "book_sig_v1"}. A second Requires kind is a reviewed diff
// (the guard table in internal/arch).
const checkBookRequirementName = "book_sig_v1"

// checkBookEngine is the engine surface the core takes.
type checkBookEngine interface {
	bookChecker
}

// checkBookStore is the read the requirement takes: HEAD's DepStore.GetBookByID,
// nil and no error for a book that does not exist.
type checkBookStore interface {
	GetBookByID(id string) (*database.Book, error)
}

// bookSigRequirement is HEAD's ReqFieldSet "book_sig_v1" (registry/deps.go,
// allowedBookFields and evalFieldSet) as a SubjectRequirement:
//   - a book with a current-era signature (HasCurrentBookSig, so a legacy-era
//     signature is absent, as there) is Ready;
//   - a book without one is Waiting: fingerprinting has not been aggregated yet;
//   - a book that does not exist is Gone (ruling D2). HEAD held it forever and
//     asked every five seconds; it can never become ready;
//   - a subject that is not a book can never be one: Gone;
//   - a store error is an error: the subject stays held and is asked again.
func bookSigRequirement(d ScoringKindDeps) *tasks.SubjectRequirement {
	return &tasks.SubjectRequirement{
		Name: checkBookRequirementName,
		Check: func(_ context.Context, subject entity.Ref) (tasks.SubjectState, error) {
			if subject.Module != "books" || subject.Kind != "books" || subject.ID == "" {
				return tasks.SubjectGone, nil
			}
			st, err := scoringStoreFor(checkBookKind, d)
			if err != nil {
				return 0, err
			}
			book, err := st.GetBookByID(subject.ID)
			if err != nil {
				return 0, err
			}
			switch {
			case book == nil:
				return tasks.SubjectGone, nil
			case book.HasCurrentBookSig():
				return tasks.SubjectReady, nil
			default:
				return tasks.SubjectWaiting, nil
			}
		},
	}
}

// checkBookNative is the native dedup.check-book kind. HEAD has no dry run, so a
// native Preview is refused (and a Debounce kind is Live-only at start anyway).
// Resume FromZero: HEAD's ResumeRequeue. It has no schedule and no NotWhile.
func (p *Plugin) checkBookNative(d ScoringKindDeps, _ func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	// nil sched: a Debounce kind may not be scheduled, and HEAD gives this one none.
	c := kindCommon(checkBookKind, nil, false)
	c.Title = "Dedup check (per-book)"
	c.Help = "Runs a per-book dedup check after import, coalescing burst enqueues " +
		"into a single batch. Requires the book audio signature to be set (book_sig_v1), " +
		"ensuring fingerprinting has completed before dedup analysis runs."
	// Writes found (F5-04's engine-writes rule, traced through Engine.CheckBook):
	// Layer 1 may MergeBooks when AutoMergeEnabled (mergeWrites), the ISBN,
	// metadata-hash, title and duration checks write candidate rows and the
	// scoring pass embeds the book (embeddings). Reads: the duration check reads
	// GetBookFiles (book_files). The write set stays kind-wide on purpose: a check
	// can merge a book it was not asked about, so Common.Subjects must not narrow it.
	// PerItem(books) instead: every book write the check makes holds its own
	// books (booklock, through bookLocked) — a Layer-1 merge the pair and their
	// version groups for the whole merge, a duration tag its one book — so a
	// check waits only for the books it actually writes.
	c.Effects = tasks.Writes(res(mergeWrites...)...).AlsoReads(res(bookres.BookFiles)...).
		PerItem(res(bookres.Books, bookres.MetadataCache, bookres.Indexes)...)
	c.Resume = tasks.ResumeFromZero
	c.Priority = tasks.PriorityLow
	c.ConcurrencyKey = tasks.Key(string(checkBookKind))
	c.Timeout = checkBookDefaultTimeout
	c.Notify = tasks.NotifyActivity // a background run; no bell badge
	taskkit.SetDebounce(&c, &tasks.Debounce{
		// Window and MaxWait are HEAD's registry defaults (5s, 60s): left zero.
		Requires:      bookSigRequirement(d),
		ParseSubjects: checkBookRefs,
	})
	return tasks.Task(checkBookKind, tasks.TaskSpec[json.RawMessage, checkBookResult]{
		Common: c,
		Run: func(rc *tasks.RC, raw json.RawMessage) (checkBookResult, error) {
			params, err := decodeNativeParams[checkBookParams](checkBookKind, raw)
			if err != nil {
				return checkBookResult{}, err
			}
			if err := kindLiveOnly(rc, checkBookKind); err != nil {
				return checkBookResult{}, err
			}
			eng, err := scoringEngineFor(checkBookKind, d, rc, true)
			if err != nil {
				return checkBookResult{}, err
			}
			env := nativeEnv(rc)
			return checkBookCore(bookLocked(rc.Context()), checkBookEnv{kindEnv: env, Engine: eng}, bookIDsOf(env.Logger, params.Subjects))
		},
	})
}
