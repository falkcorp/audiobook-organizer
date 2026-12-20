// file: internal/plugins/maintenance/manual_only_followups_test.go
// guid: 414c97a5-21fa-425f-81df-a00e9bf95fd6

package maintenance

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/applygate"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/franchise"
)

// Follow-ups to the whole-book owner-manual check (PR #3754 review): a read
// failure fails only what it touches, the regroup snapshot holds no
// BookFile per row, and author-path-link re-checks before it writes.

// --- itunes.clone-into-library: read failure ---

// icTagFailDeps serves a tag reader whose reads all fail.
type icTagFailDeps struct{ icTestDeps }

type icTagFailReader struct{ BookTagReader }

func (icTagFailReader) GetBookTagsDetailed(string) ([]database.BookTag, error) {
	return nil, errors.New("simulated tag read failure")
}

func (d icTagFailDeps) BookTagReader() BookTagReader {
	return icTagFailReader{d.icTestDeps.BookTagReader()}
}

// A group whose source's owner-manual check cannot be done is skipped as
// owner_manual_check_failed, not cloned and not counted as owner-manual.
func TestITunesClone_OwnerManualReadFailure(t *testing.T) {
	f := newICFixture(t)
	f.book(t, "K", "vg-k", "Book K", []string{f.itunes("Book K.m4b")})
	p := &Plugin{deps: icTagFailDeps{f.deps}, reflinkFile: f.reflink}
	rep, err := p.itunesCloneIntoLibrary(context.Background(), icParams{GroupIDs: []string{"vg-k"}}, f.root, &opIDReporter{id: "op-ic-test"})
	require.NoError(t, err)
	g := icGroup(t, rep, "vg-k")
	require.Equal(t, icDecisionSkip, g.Decision, "%+v", g)
	require.Equal(t, applygate.ReasonOwnerManualCheckFailed, g.Reason, "%+v", g)
	require.Contains(t, g.Error, "owner-manual check")
}

// --- author-strip-merge relink: read failure ---

// A title-as-author book whose owner-manual check cannot be done is failed:
// not relinked, not counted as owner-manual.
func TestAuthorStripMerge_RelinkOwnerManualReadFailure(t *testing.T) {
	f := newRelinkFixture()
	f.fetched["bk-t"] = "B.T. Wayne"
	f.tagErr = map[string]error{"bk-t": errors.New("simulated tag read failure")}
	calls, summary := f.run(t, `{"apply":true,"relink_title_as_author":true,"delete_title_as_author":true}`)
	if len(calls.setAuthors["bk-t"]) != 0 {
		t.Errorf("a book whose owner-manual check failed was rewritten: %v", calls.setAuthors["bk-t"])
	}
	wantSummary(t, summary, "relink-skipped-owner-manual=0 ", "relink-failed=1 ")
}

// --- author-path-link: apply-time re-check ---

// The apply re-runs the owner-manual check on fresh reads: a franchise: tag
// that appears after the classify pass holds the book, and a read that fails
// only at apply time fails it. Nothing is written for either.
func TestAuthorPathLink_ApplyRechecksOwnerManual(t *testing.T) {
	f := &pathLinkFixture{}
	f.author(1, "Charles Dickens")
	f.filler(1, 4)
	path := func(id string) string {
		return "/mnt/bigdata/books/audiobook-organizer/Charles Dickens/" + id + "/x.m4b"
	}
	for _, id := range []string{"clean", "late-tag", "late-fail"} {
		f.book(id, path(id), nil)
	}
	s := f.store(t)
	var mu sync.Mutex
	reads := map[string]int{}
	s.GetBookTagsDetailedFunc = func(bookID string) ([]database.BookTag, error) {
		mu.Lock()
		reads[bookID]++
		n := reads[bookID]
		mu.Unlock()
		if n == 1 {
			return nil, nil // the classify pass sees nothing
		}
		switch bookID {
		case "late-tag":
			return []database.BookTag{{BookID: bookID, Tag: franchise.Tags(franchise.BigFinish, "")[0]}}, nil
		case "late-fail":
			return nil, errors.New("simulated tag read failure")
		}
		return nil, nil
	}
	var wrote []string
	s.SetBookAuthorsFunc = func(bookID string, _ []database.BookAuthor) error {
		mu.Lock()
		wrote = append(wrote, bookID)
		mu.Unlock()
		return nil
	}

	res := runPathLink(t, New(&fakeDeps{store: s}), `{"dry_run":true}`)
	require.Equal(t, authorPathLinkWouldLink, outcomeOf(t, res, "clean").Outcome, "control: a clean book links")
	_, listed := findChange(res, "late-tag")
	require.False(t, listed, "late-tag is owner_manual_only (counter-only), but it was listed")
	require.Equal(t, 1, res.Outcomes[authorPathLinkOwnerManual], "outcomes=%v", res.Outcomes)
	fail := outcomeOf(t, res, "late-fail")
	require.Equal(t, authorPathLinkFailed, fail.Outcome)
	require.Contains(t, fail.Error, "owner-manual check")
	require.Empty(t, wrote, "a dry run writes nothing")
}
