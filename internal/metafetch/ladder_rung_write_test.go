// file: internal/metafetch/ladder_rung_write_test.go
// guid: 4b7e2c91-5d3a-4f68-a0c2-8e1f6d9b3a57

package metafetch

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
)

// The batch fetch's ladder writes a later stand-in's answer into the PRIMARY
// question's row (SearchOptions.RowQuery). These pin that the rung adds its
// candidates and its own stamp, and nothing it did not answer.

const rungTitle = "Batman Year One"

func (f *owedFixture) primary(opts SearchOptions) (*MetadataCandidateCache, *SearchMetadataResponse) {
	f.t.Helper()
	opts.BypassFetchCache = true
	opts.StandInSource = "transcribed_title"
	entry, resp, err := f.mfs.FetchAndCacheWithResponse(context.Background(), nil, f.bk.ID, owedTitle, "", "", "", opts)
	require.NoError(f.t, err)
	return entry, resp
}

func (f *owedFixture) rung(source string) (*MetadataCandidateCache, *SearchMetadataResponse) {
	f.t.Helper()
	opts := SearchOptions{BypassFetchCache: true, MergeWithCached: true, RowQuery: owedTitle,
		StandInSource: source, StandInQuery: rungTitle, LadderRung: true}
	opts.CarryFrom(f.row())
	entry, resp, err := f.mfs.FetchAndCacheWithResponse(context.Background(), nil, f.bk.ID, rungTitle, "", "", "", opts)
	require.NoError(f.t, err)
	return entry, resp
}

// A source the primary owes an answer, heard on a later rung, has answered
// another question: the primary's debt stays.
func TestLadderRungWrite_KeepsThePrimarysOwedDebt(t *testing.T) {
	f := newOwedFixture(t, true)
	_, resp := f.primary(SearchOptions{})
	f.record(resp, OwedUpdate{Failed: map[string]string{"B": metadata.CauseUpstream}, Answered: []string{"A"}})
	debt := f.row().OwedSources["B"]
	require.Equal(t, 1, debt.Attempts)

	f.b.byTitleErr = nil
	withNow(t, f.t0.Add(time.Hour))
	f.rung("title")
	row := f.row()
	assert.Equal(t, map[string]database.OwedSource{"B": debt}, row.OwedSources,
		"a later rung that heard B forgave the debt B owes the primary question")
	assert.Contains(t, row.RungAttempts, RungKey("title", rungTitle), "every chain source answered the rung")
	assert.Equal(t, row.SourceHash, BatchSourceHash(f.bk.ID, owedTitle, ""), "the row stays the primary's")
}

// A rung's empty answers are not the primary's: Audible failing the primary and
// answering "nothing" to a rung must not settle the primary as known-empty.
func TestLadderRungWrite_EmptyRungAnswerDoesNotSettleThePrimary(t *testing.T) {
	f := newOwedFixture(t, false)
	f.a.results, f.b.results = nil, nil
	f.a.byTitleErr = &metadata.ProviderStatusError{Provider: "a", Status: 503, Body: "unavailable"}
	f.primary(SearchOptions{})
	before := f.row()
	require.NotContains(t, before.EmptyAnswers, "A")
	require.Contains(t, before.EmptyAnswers, "B")

	f.a.byTitleErr = nil
	withNow(t, f.t0.Add(time.Hour))
	f.rung("title")
	row := f.row()
	assert.NotContains(t, row.EmptyAnswers, "A", "A's empty answer to the rung was recorded as its answer to the primary")
	assert.Equal(t, before.LastEmptyFetchAt, row.LastEmptyFetchAt, "the rung re-dated the primary's last empty look")
	_, verdict, ask := f.mfs.CachedBatchVerdict(f.bk, owedTitle, "")
	assert.NotEqual(t, BatchVerdictKnownEmpty, verdict, "the primary is settled known-empty though A never answered it")
	assert.Contains(t, ask, "A")
}

// A rung a chain source could not answer is not answered: no stamp, so the
// ladder asks it again and Google Books is not funded on it. What the other
// source found is still merged.
func TestLadderRungWrite_FailedSourceLeavesTheRungUnstamped(t *testing.T) {
	f := newOwedFixture(t, false)
	f.primary(SearchOptions{})
	f.b.byTitleErr = &metadata.ProviderStatusError{Provider: "b", Status: 503, Body: "unavailable"}
	f.a.results = gothamAnswer(rungTitle, "Bruce Wayne")
	withNow(t, f.t0.Add(time.Hour))
	_, resp := f.rung("title")
	require.Contains(t, resp.SourcesFailed, "B")
	row := f.row()
	assert.NotContains(t, row.RungAttempts, RungKey("title", rungTitle), "a rung B failed was stamped answered")
	assert.Contains(t, row.RungAttempts, "transcribed_title"+rungKeySep, "the primary's stamp stays")
	var titles []string
	for _, c := range candidatesOfRow(t, row) {
		titles = append(titles, c.Title)
	}
	assert.Contains(t, titles, rungTitle, "A's find on the rung is kept")
	assert.Contains(t, titles, owedTitle, "the primary's candidates are kept")
}

// A primary refetch that REPLACES the row drops what the later rungs found, so
// it drops their stamps too and the ladder asks them again; one that keeps the
// candidates (an empty answer) keeps the stamps.
func TestPrimaryWrite_ReplacingTheRowDropsTheRungStamps(t *testing.T) {
	f := newOwedFixture(t, false)
	f.primary(SearchOptions{})
	f.a.results = gothamAnswer(rungTitle, "Bruce Wayne")
	withNow(t, f.t0.Add(time.Hour))
	f.rung("title")
	require.Contains(t, f.row().RungAttempts, RungKey("title", rungTitle))

	// An empty primary refetch keeps every candidate, so the stamp stands.
	f.a.results, f.b.results = nil, nil
	withNow(t, f.t0.Add(2*time.Hour))
	f.primary(SearchOptions{})
	require.Contains(t, f.row().RungAttempts, RungKey("title", rungTitle), "an empty refetch kept the rung's candidates but dropped its stamp")

	// A refetch with results replaces the row: the rung's find is gone.
	f.a.results = gothamAnswer(owedTitle, "Bruce Wayne")
	withNow(t, f.t0.Add(3*time.Hour))
	f.primary(SearchOptions{})
	row := f.row()
	for _, c := range candidatesOfRow(t, row) {
		require.NotEqual(t, rungTitle, c.Title, "fixture: the replace must drop the rung's candidate")
	}
	assert.NotContains(t, row.RungAttempts, RungKey("title", rungTitle), "the rung's candidates were replaced but its stamp says it need not be asked")
	assert.Contains(t, row.RungAttempts, "transcribed_title"+rungKeySep)
}

func candidatesOfRow(t *testing.T, e *MetadataCandidateCache) []MetadataCandidate {
	t.Helper()
	var out []MetadataCandidate
	for _, raw := range e.Candidates {
		var c MetadataCandidate
		require.NoError(t, json.Unmarshal(raw, &c))
		out = append(out, c)
	}
	return out
}
