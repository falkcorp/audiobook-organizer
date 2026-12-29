// file: internal/server/candidate_ladder.go
// guid: 9b2f6e41-7d08-4c3a-b5e2-1a8c4f3d7e60
//
// The batch candidate fetch's stand-in ladder (owner ruling 2026-11-29).
//
// Provider x stand-in order, binding:
//
//	stage 1  Audible + Audnexus (the chain)  every rung in order: transcript,
//	                                         own title, folder, file stem, series
//	                                         and number (WithSeriesRung); the
//	                                         next rung only when the last one
//	                                         left nothing usable that agrees
//	stage 2  Open Library                    once per book, primary rung, only
//	                                         after every rung is answered
//	stage 3  Google Books                    once per book, primary rung, only
//	                                         after stage 2 and a finished ladder
//
// Every rung's answer merges into the book's ONE cache row (MergeWithCached +
// CarryFrom), whose identity (hash, fingerprint) stays the PRIMARY rung's
// (SearchOptions.RowQuery), so the verdict, the selection and the apply gate
// read it as they always did.

package server

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"golang.org/x/time/rate"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/metabatch"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/util"
)

// Outcomes a rung's chain ask is recorded with.
const (
	rungOutcomeAnswered = "answered"
	rungOutcomeFailed   = "failed"
)

// rungRecorder is the seam the per-book outcome ledger plugs into: one call
// per ladder rung asked, with its outcome. The row's RungAttempts already
// carry the state the ladder itself needs; this only reports.
type rungRecorder interface {
	RecordRung(bookID string, rung metabatch.SearchRung, outcome string)
}

type noopRungRecorder struct{}

func (noopRungRecorder) RecordRung(string, metabatch.SearchRung, string) {}

// candidateRungRecorder is replaced by the ledger once it exists.
var candidateRungRecorder rungRecorder = noopRungRecorder{}

// transcriptSettings is the reader of the ladder's runtime switches: the
// server's own store. nil (a test server without one) reads as the defaults.
func (s *Server) transcriptSettings() metabatch.SettingReader {
	if s == nil || s.store == nil {
		return nil
	}
	return s.store
}

// rungAuthor is the author a rung asks with: the transcription's for the
// transcript rung when it heard one, else the book's tag author.
func rungAuthor(r metabatch.SearchRung, tagAuthor string) string {
	if a := strings.TrimSpace(r.Author); a != "" {
		return a
	}
	return tagAuthor
}

// ladderRungsDone reports whether the ladder has nothing left to ask for the
// row entry: every rung after the primary either has its chain answer on the
// row within the known-empty TTL, or comes after rungs whose answer already
// satisfied the ladder (satisfied). The primary is the question the row itself
// answers, so it needs no stamp. It is the fallback providers' gate: a book
// whose ladder still has rungs to ask is not asked of Open Library, and never
// spends the shared Google Books budget.
func ladderRungsDone(entry *database.MetadataCandidateCache, rungs []metabatch.SearchRung, satisfied func(asked []metabatch.SearchRung) bool, now time.Time) bool {
	for i := 1; i < len(rungs); i++ {
		if metafetch.RungAnswered(entry, rungs[i].Source, rungs[i].Title, now) {
			continue
		}
		return satisfied(rungs[:i])
	}
	return true
}

// ladderWaiting reports whether the rung the ladder resumes at failed too
// recently to be asked again, and when it may be. It is meaningful for a ladder
// that is not done (ladderRungsDone): the first unanswered rung holds the
// ones after it.
func ladderWaiting(entry *database.MetadataCandidateCache, rungs []metabatch.SearchRung, now time.Time) (rung metabatch.SearchRung, until time.Time, waiting bool) {
	for i := 1; i < len(rungs); i++ {
		if metafetch.RungAnswered(entry, rungs[i].Source, rungs[i].Title, now) {
			continue
		}
		until, waiting = metafetch.RungWaiting(entry, rungs[i].Source, rungs[i].Title, now)
		return rungs[i], until, waiting
	}
	return metabatch.SearchRung{}, time.Time{}, false
}

// ladderSatisfiedStore is what judging a candidate usable reads: the owner's
// rejections and the book's files (for its runtime).
type ladderSatisfiedStore interface {
	metabatch.RejectedCandidateReader
	database.BookFilesGetter
}

// ladderSatisfied reports whether entry already holds the book one of the asked
// rungs named: ONE candidate that is usable (the apply gate's refusals,
// metabatch.CandidateRefusal) and whose title agrees with an asked rung's
// (util.TitleAgrees with the candidate's series position). Both facts on the
// same candidate: a hit that agrees but that the gate refuses (an ASIN that
// contradicts the book's, an owner rejection) found nothing the owner can use,
// and a usable hit that names another work was not what any rung asked for, so
// neither ends the ladder. A candidate marked TranscriptDisagrees never counts:
// its rung's title names another work than the book's own (a misfiled file), so
// finding it settles nothing and the own-title rung still gets its turn.
func ladderSatisfied(store ladderSatisfiedStore, book *database.Book, entry *database.MetadataCandidateCache, asked []metabatch.SearchRung) bool {
	return metabatch.UsableCandidateWhere(store, store, book, entry, func(c *metafetch.MetadataCandidate) bool {
		return candidateAnswersRung(c, asked)
	})
}

// candidateAnswersRung reports whether c is the book one of rungs asked for:
// not marked TranscriptDisagrees, and its title agrees with the rung's.
func candidateAnswersRung(c *metafetch.MetadataCandidate, rungs []metabatch.SearchRung) bool {
	if c.TranscriptDisagrees {
		return false
	}
	for _, r := range rungs {
		if util.TitleAgrees(c.Title, c.SeriesPosition, r.Title) {
			return true
		}
	}
	return false
}

type ladderRestInput struct {
	store        candidateFetchStore
	limiter      *rate.Limiter
	book         *database.Book
	rungs        []metabatch.SearchRung
	primaryTitle string
	tagAuthor    string
	chainOnly    []string
	force        bool
	entry        *metafetch.MetadataCandidateCache
	// disagrees marks the candidates of the transcript rung (not the other
	// rungs') as TranscriptDisagrees.
	disagrees bool
}

// runLadderRest asks the chain (Audible, Audnexus: in.chainOnly, never a
// fallback provider) every rung after the primary that is not already
// answered on the row, in order, stopping once the row holds a usable
// candidate that agrees with a rung already asked. Each answer is MERGED into
// the row; an empty one keeps it. It returns the row as it stands. An error
// stops the ladder at that rung: the rungs answered so far are stamped, so the
// next run resumes after them. A rung that failed is charged to the row and
// not asked again before its backoff runs out (metafetch.RungWaiting): the
// ladder then stops at it without an error, and the caller reads the wait
// (ladderWaiting). With force every rung is asked afresh.
func (s *Server) runLadderRest(ctx context.Context, mfs *metafetch.Service, in ladderRestInput) (*metafetch.MetadataCandidateCache, error) {
	entry := in.entry
	for i := 1; i < len(in.rungs); i++ {
		if err := ctx.Err(); err != nil {
			return entry, err
		}
		rung := in.rungs[i]
		if !in.force && metafetch.RungAnswered(entry, rung.Source, rung.Title, mfs.Now()) {
			continue
		}
		// Stop once a rung already asked found the book it asked for
		// (ladderSatisfied): the next stand-in would only add noise and
		// Audible calls.
		if entry != nil && ladderSatisfied(in.store, in.book, entry, in.rungs[:i]) {
			break
		}
		if !in.force {
			if _, waiting := metafetch.RungWaiting(entry, rung.Source, rung.Title, mfs.Now()); waiting {
				break
			}
		}
		// failed charges this rung to the row. A cancelled run says nothing
		// about the providers.
		failed := func(cause string) {
			candidateRungRecorder.RecordRung(in.book.ID, rung, rungOutcomeFailed)
			if entry == nil || ctx.Err() != nil {
				return
			}
			if err := mfs.RecordRungFailure(in.book.ID, entry.SearchFingerprint, rung.Source, rung.Title, cause, in.force); err != nil {
				candidateFetchLog.Warn("record failed stand-in: book=%s rung=%s err=%v",
					logger.SanitizeLogValue(in.book.ID), rung.Source, logger.SanitizeLogValue(err.Error()))
			}
		}
		opts := metafetch.SearchOptions{
			OnlySources:      in.chainOnly,
			BypassFetchCache: in.force,
			MergeWithCached:  true,
			MergeRank:        metabatch.MergeRanker(in.store, in.store, in.book),
			RowQuery:         in.primaryTitle,
			RowAuthor:        in.tagAuthor,
			StandInSource:    rung.Source,
			StandInQuery:     rung.Title,
			LadderRung:       true,
		}
		if metabatch.IsTranscribedSource(rung.Source) {
			opts.StandInDisagrees = in.disagrees
		}
		if rung.Volume != "" {
			opts.InSeries, opts.InSeriesVolume = rung.Title, rung.Volume
		}
		opts.CarryFrom(entry)
		fetched, resp, err := mfs.FetchAndCacheWithResponse(ctx, in.limiter, in.book.ID, rung.Title, rungAuthor(rung, in.tagAuthor), "", "", opts)
		if err != nil {
			failed(metadata.FailureCause(err))
			return entry, fmt.Errorf("search stand-in %s %q: %w", rung.Source, rung.Title, err)
		}
		if fetched != nil {
			// What the sources that did answer found is kept on the row.
			entry = fetched
		}
		if resp != nil && len(resp.SourcesFailed) > 0 {
			// A chain source could not answer this rung (a 5xx, a throttle
			// hold, a timeout): the rung is NOT answered -- the row carries
			// no stamp for it (metafetch cacheSearchResponse) -- and the
			// ladder stops here, so neither a later rung nor a fallback
			// provider is asked on an unfinished ladder. A run after its
			// backoff asks this rung again.
			failed(rungFailureCause(resp))
			return entry, fmt.Errorf("search stand-in %s %q: %s", rung.Source, rung.Title, failedSourcesText(resp.SourcesFailed))
		}
		candidateRungRecorder.RecordRung(in.book.ID, rung, rungOutcomeAnswered)
	}
	return entry, nil
}

// rungFailureCause is why the chain sources of resp failed: a cause that
// reached a provider when any did, so a rung one source was held on and another
// refused is charged as an ask.
func rungFailureCause(resp *metafetch.SearchMetadataResponse) string {
	errs := resp.SourceErrors()
	names := make([]string, 0, len(resp.SourcesFailed))
	for n := range resp.SourcesFailed {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		c := metadata.FailureCause(errs[n])
		if c == "" {
			c = metadata.CauseOther
		}
		if c != metadata.CauseHeld {
			return c
		}
	}
	return metadata.CauseHeld
}

// failedSourcesText names each failed source with its error, in name order.
func failedSourcesText(failed map[string]string) string {
	names := make([]string, 0, len(failed))
	for n := range failed {
		names = append(names, n)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, n := range names {
		parts = append(parts, n+" failed: "+failed[n])
	}
	return strings.Join(parts, "; ")
}

// ladderChainOnly is the chain sources (Audible, Audnexus) a ladder rung may
// ask: the active sources less every fallback provider. EMPTY means the ladder
// cannot run at all -- metafetch reads an empty OnlySources as "every source",
// so a rung asked with it would reach Open Library and Google Books.
func ladderChainOnly(chainNames []string, plan []fallbackProvider) []string {
	return splitFallback(chainNames, plan)
}

// batchPrimaryQuery is the question a batch candidate fetch's cache row is
// identified by for book: the primary rung of the ladder
// (metabatch.ResolveBatchSearchLadder), or the own-title-first query when the
// rollback flag is off. The selection, the batch verdict and the apply gate
// all recompute through this,
// so they cannot disagree with the fetch about which row is the book's.
//
// The rollback flag is read from files itself, which must serve settings: a
// reader that could not would read the flag as ON, and turning the feature
// off would then leave the apply paths resolving the transcript-first query
// while the fetch had gone back to the old one.
func batchPrimaryQuery(files primaryQueryReader, book *database.Book) metabatch.CandidateSearchQuery {
	return metabatch.ResolveBatchSearchQueryMemo(files, book, nil, metabatch.TranscriptFirstSearchEnabled(files))
}

// primaryQueryReader is what batchPrimaryQuery reads: the resolver's store
// and the ladder's runtime switches.
type primaryQueryReader interface {
	metabatch.SearchQueryReader
	metabatch.SettingReader
}

// settingReaderFor returns the reader of the ladder's switches for a fetch
// over store: the store itself when it serves settings (the real one does),
// else the server's own store; nil reads as the defaults.
func (s *Server) settingReaderFor(store any) metabatch.SettingReader {
	if sr, ok := store.(metabatch.SettingReader); ok {
		return sr
	}
	return s.transcriptSettings()
}

// standInDisagrees reports whether the book's primary rung is a transcript
// naming a different work than the book's own searchable title: the marker
// "transcript disagrees with title" its candidates carry.
func standInDisagrees(files metabatch.SearchQueryReader, book *database.Book, primary metabatch.CandidateSearchQuery, memo *metabatch.FolderMemo) bool {
	if !metabatch.IsTranscribedSource(primary.Source) || !metabatch.OwnTitleSearchable(files, book, memo) {
		return false
	}
	return metabatch.TranscriptDisagreesWithTitle(book.Title, primary.Title)
}
