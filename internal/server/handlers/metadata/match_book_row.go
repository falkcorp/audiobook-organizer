// file: internal/server/handlers/metadata/match_book_row.go
// guid: a1542971-746a-4acb-9578-e21b1309806d

package metadatahandler

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/metabatch"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/scanlock"
)

// Finding and applying a provider's record for one book, for a caller with no
// HTTP request of its own (the AI edit tools). The checks are the web apply's.

// MatchRefusal is a refusal whose text is for the person asking.
type MatchRefusal struct{ Reason string }

func (r *MatchRefusal) Error() string { return r.Reason }

func refuseMatch(format string, a ...any) error { return &MatchRefusal{fmt.Sprintf(format, a...)} }

// matchLockWait bounds the wait for a book the library scan is reading. A var
// so tests can shorten it.
var matchLockWait = 5 * time.Second

// FindMatches asks the providers for records of a book, best first. With no
// query and no author it is the book's own search and uses the stored answer
// while it still fits the book.
func (h *Handler) FindMatches(ctx context.Context, id, query, author string) ([]metafetch.MetadataCandidate, error) {
	opts := metafetch.SearchOptions{BypassProviderThrottle: true}
	if query != "" || author != "" {
		opts.SeriesQuestion = true
		resp, err := h.metadataFetchService.SearchMetadataForBookWithOptions(id, query, author, "", "", opts)
		if err != nil {
			return nil, matchSearchErr(err)
		}
		return metafetch.SortForDisplay(resp.Results), nil
	}
	entry, _, err := h.metadataFetchService.GetCachedCandidates(id)
	if err != nil || entry == nil || entry.Stale {
		book, berr := h.store.GetBookByID(id)
		if berr != nil {
			return nil, berr
		}
		if book != nil {
			opts.MergeRank = metabatch.MergeRanker(h.store, h.store, book)
		}
		if entry, err = h.metadataFetchService.FetchAndCache(ctx, id, "", "", "", "", opts); err != nil {
			return nil, matchSearchErr(err)
		}
	}
	return metafetch.SortForDisplay(decodeCachedCandidates(entry)), nil
}

func matchSearchErr(err error) error {
	if errors.Is(err, metafetch.ErrNoSourceAnswered) {
		return refuseMatch("No metadata provider answered. Try again later.")
	}
	return err
}

// MatchProblem says why cand cannot be applied to a book, nil when it can. The
// apply asks again.
func (h *Handler) MatchProblem(id string, cand *metafetch.MetadataCandidate) error {
	book, err := h.store.GetBookByID(id)
	if err != nil {
		return err
	}
	if conflict := asinConflictRefusal(book, cand, ""); conflict != nil {
		return matchRefusal(conflict)
	}
	return matchRefusal(ownerRejectedRefusal(h.store, id, cand))
}

func matchRefusal(err error) error {
	if c, ok := errors.AsType[*errASINConflict](err); ok {
		return refuseMatch("This record is another edition than the book says it is (ASIN %s, the book has %s). A person can still apply it in the web app.",
			c.CandidateASIN, c.BookASIN)
	}
	if _, ok := errors.AsType[*errOwnerRejected](err); ok {
		return refuseMatch("A person rejected this record for this book.")
	}
	if errors.Is(err, metafetch.ErrApplyPolicyBlocked) {
		return refuseMatch("This book is marked to be left alone by metadata matching.")
	}
	return err
}

// PreviewMatch is what ApplyMatch would change.
func (h *Handler) PreviewMatch(id string, cand metafetch.MetadataCandidate) (*metafetch.ApplyPreview, error) {
	if err := h.MatchProblem(id, &cand); err != nil {
		return nil, err
	}
	p, err := h.matchPreviewer.PreviewMetadataCandidateWithOptions(id, cand, false, metafetch.ApplyOptions{BookRowOnly: true})
	return p, matchRefusal(err)
}

// MatchPreviewer is the metadata service's dry run of an apply.
type MatchPreviewer interface {
	PreviewMetadataCandidateWithOptions(id string, candidate metafetch.MetadataCandidate, writeBack bool, opts metafetch.ApplyOptions) (*metafetch.ApplyPreview, error)
}

// SetMatchPreviewer installs the dry run PreviewMatch answers from.
func (h *Handler) SetMatchPreviewer(p MatchPreviewer) { h.matchPreviewer = p }

// ApplyMatch writes a record to the book's row and credits, which one undo
// takes back whole: no cover, no track titles, no merge with another copy.
// Writing the audio files is left to the caller.
func (h *Handler) ApplyMatch(ctx context.Context, id string, cand metafetch.MetadataCandidate) error {
	lockCtx, cancel := context.WithTimeout(ctx, matchLockWait)
	hold, err := scanlock.Books.LockSet(lockCtx, []string{id})
	cancel()
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return refuseMatch("The library scan is reading this book. Try again in a minute.")
	}
	defer hold.Release()
	no := false
	_, err = h.applyCandidateCore(metafetch.WithRename(ctx, false), id, cand, nil, &no, "", "", true)
	return matchRefusal(err)
}
