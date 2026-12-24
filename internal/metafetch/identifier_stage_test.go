// file: internal/metafetch/identifier_stage_test.go
// guid: 6d1f8b23-9e4a-4c57-a0b6-3f2e7c9d5a18

package metafetch

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
)

// The identifier stage (identifier_stage.go): an ISBN and an ASIN read out of
// a book's names are asked BEFORE any title question, and what they find is
// scored like any title answer -- evidence, not proof.

const (
	idNameASIN = "B0GOTHAM99"      // fake, in the ASIN grammar
	idISBN13   = "9780000000019"   // synthetic, right check digit
	idISBN10   = "0000000019"      // its ISBN-10
	idTitle    = "Batman Year One" // the book's own title
	idAuthor   = "Bruce Wayne"
)

// eventLog records every provider question in the order asked.
type eventLog struct {
	mu     sync.Mutex
	events []string
}

func (l *eventLog) add(e string) {
	l.mu.Lock()
	l.events = append(l.events, e)
	l.mu.Unlock()
}

func (l *eventLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.events...)
}

// loggedProvider is a title source that logs each title question.
type loggedProvider struct {
	id, name string
	log      *eventLog
	answer   []metadata.BookMetadata
}

func (p *loggedProvider) Name() string       { return p.name }
func (p *loggedProvider) ProviderID() string { return p.id }
func (p *loggedProvider) SearchByTitle(_ context.Context, title string) ([]metadata.BookMetadata, error) {
	p.log.add("title:" + p.id + ":" + title)
	return p.answer, nil
}
func (p *loggedProvider) SearchByTitleAndAuthor(_ context.Context, title, author string) ([]metadata.BookMetadata, error) {
	p.log.add("title:" + p.id + ":" + title)
	return p.answer, nil
}

// contextualProvider is a loggedProvider that also answers SearchByContext,
// logging the context it was handed.
type contextualProvider struct {
	loggedProvider
	byISBN []metadata.BookMetadata
	seen   []metadata.SearchContext
}

func (p *contextualProvider) SearchByContext(_ context.Context, sc *metadata.SearchContext) ([]metadata.BookMetadata, error) {
	p.log.add("ctx:" + p.id + ":" + sc.ISBN13)
	p.seen = append(p.seen, *sc)
	return p.byISBN, nil
}

type idRun struct {
	svc   *Service
	resp  *SearchMetadataResponse
	log   *eventLog
	book  *database.Book
	hcCtx *contextualProvider
	gbCtx *contextualProvider
}

// idSearch runs one search of book with an Audible title source answering
// titleAnswer, a Hardcover-like and a Google-like contextual source, an ASIN
// override answering asinAnswer for idNameASIN, and a dump override
// answering dumpAnswer for idISBN13.
func idSearch(t *testing.T, book *database.Book, opts SearchOptions, query string,
	titleAnswer []metadata.BookMetadata, asinAnswer, dumpAnswer *metadata.BookMetadata) idRun {
	t.Helper()
	log := &eventLog{}
	audible := &loggedProvider{id: metadata.SourceIDAudible, name: "Audible", log: log, answer: titleAnswer}
	hc := &contextualProvider{loggedProvider: loggedProvider{id: metadata.SourceIDHardcover, name: "Hardcover", log: log}}
	gb := &contextualProvider{loggedProvider: loggedProvider{id: metadata.SourceIDGoogleBooks, name: "Google Books", log: log}}
	svc := fanoutHarness(t, book, audible, hc, gb)
	svc.asinLookupOverride = func(_ context.Context, provider, asin string) (*metadata.BookMetadata, error) {
		log.add("asin:" + provider + ":" + asin)
		if asin == idNameASIN && asinAnswer != nil {
			r := *asinAnswer
			return &r, nil
		}
		return nil, nil
	}
	svc.localISBNLookupOverride = func(isbn string) *metadata.BookMetadata {
		log.add("dump:" + isbn)
		if isbn == idISBN13 && dumpAnswer != nil {
			r := *dumpAnswer
			return &r
		}
		return nil
	}
	resp, err := svc.SearchMetadataForBookWithOptions(book.ID, query, idAuthor, "", "", opts)
	require.NoError(t, err)
	return idRun{svc: svc, resp: resp, log: log, book: book, hcCtx: hc, gbCtx: gb}
}

func nameIDBook(ni *database.NameIdentifiers) *database.Book {
	d := 36000
	return &database.Book{ID: "bat-1", Title: idTitle, Duration: &d, NameIdentifiers: ni}
}

func candidateByASIN(t *testing.T, resp *SearchMetadataResponse, asin string) MetadataCandidate {
	t.Helper()
	for _, c := range resp.Results {
		if c.ASIN == asin {
			return c
		}
	}
	t.Fatalf("no candidate with ASIN %s in %d results", asin, len(resp.Results))
	return MetadataCandidate{}
}

func firstTitleQuestion(events []string) int {
	for i, e := range events {
		if strings.HasPrefix(e, "title:") {
			return i
		}
	}
	return len(events)
}

func hasStep(c MetadataCandidate, id string) bool {
	if c.ScoreBreakdown == nil {
		return false
	}
	for _, s := range c.ScoreBreakdown.Steps {
		if s.ID == id {
			return true
		}
	}
	return false
}

// A name's ASIN is looked up before any title question, its candidate records
// the folder as its source, and nothing is written to the book.
func TestIdentifierStage_NameASINIsAskedFirstAndRecorded(t *testing.T) {
	book := nameIDBook(&database.NameIdentifiers{ASIN: idNameASIN, ASINSource: "folder_name"})
	run := idSearch(t, book, SearchOptions{}, idTitle,
		[]metadata.BookMetadata{{Title: "Batman: Hush", Author: "Jeph Loeb", ASIN: "B0HUSH0001", DurationSec: 30000}},
		&metadata.BookMetadata{Title: "Batman: Year One", Author: idAuthor, ASIN: idNameASIN, DurationSec: 36000, CoverURL: "c"},
		nil)

	ev := run.log.all()
	require.NotEmpty(t, ev)
	assert.Equal(t, "asin:"+metadata.SourceIDAudible+":"+idNameASIN, ev[0], "the name's ASIN is the first question: %v", ev)
	assert.Less(t, 0, firstTitleQuestion(ev), "a title question was asked before the identifier: %v", ev)

	c := candidateByASIN(t, run.resp, idNameASIN)
	assert.Equal(t, SearchQuerySourceASINFolderName, c.SearchQuerySource)
	assert.Equal(t, idNameASIN, c.SearchQuery)
	assert.Nil(t, book.ASIN, "the search wrote the name's ASIN onto the book")
}

// The book's own ISBN goes to the dump and to the contextual source with an
// ISBN-only context, never to Google Books, all before a title question.
func TestIdentifierStage_OwnISBNIsAskedFirstAndNeverOfGoogle(t *testing.T) {
	book := nameIDBook(nil)
	isbn := idISBN13
	book.ISBN13 = &isbn
	run := idSearch(t, book, SearchOptions{}, idTitle, nil, nil,
		&metadata.BookMetadata{Title: "Batman: Year One", Author: idAuthor, ISBN13: idISBN13, CoverURL: "c"})

	ev := run.log.all()
	ft := firstTitleQuestion(ev)
	require.Less(t, 1, ft, "two identifier questions come first: %v", ev)
	assert.ElementsMatch(t, []string{"dump:" + idISBN13, "ctx:" + metadata.SourceIDHardcover + ":" + idISBN13}, ev[:ft])

	require.Len(t, run.hcCtx.seen, 1)
	assert.Equal(t, metadata.SearchContext{ISBN13: idISBN13, ISBN10: idISBN10}, run.hcCtx.seen[0],
		"the context carries the ISBN alone: no title a source could fall back to")
	assert.Empty(t, run.gbCtx.seen, "Google Books is never asked by the identifier stage")

	var found bool
	for _, c := range run.resp.Results {
		if c.ISBN13 == idISBN13 {
			found = true
			assert.Equal(t, SearchQuerySourceISBN, c.SearchQuerySource)
			assert.Equal(t, idISBN13, c.SearchQuery)
		}
	}
	assert.True(t, found, "the dump's answer is a candidate")
}

// When a title question finds the very product the identifier found, the
// identifier's candidate wins the dedupe: the pool keeps one candidate, and it
// says the identifier found it.
func TestIdentifierStage_IdentifierWinsTheDedupe(t *testing.T) {
	same := metadata.BookMetadata{Title: "Batman: Year One", Author: idAuthor, ASIN: idNameASIN, DurationSec: 36000, CoverURL: "c"}
	run := idSearch(t, nameIDBook(&database.NameIdentifiers{ASIN: idNameASIN, ASINSource: "file_name"}),
		SearchOptions{StandInSource: "title", StandInQuery: idTitle}, idTitle, []metadata.BookMetadata{same}, &same, nil)
	n := 0
	for _, c := range run.resp.Results {
		if c.ASIN == idNameASIN {
			n++
			assert.Equal(t, SearchQuerySourceASINFileName, c.SearchQuerySource)
		}
	}
	assert.Equal(t, 1, n, "one candidate per product")
}

// The gate is not loosened: a name's ASIN that names another book scores
// exactly as the same answer found by a title question, gets no ASIN floor
// or boost, and does not outrank the book.
func TestIdentifierStage_NameASINAnswerScoresLikeATitleAnswer(t *testing.T) {
	wrong := metadata.BookMetadata{Title: "The Killing Joke", Author: "Jack Napier", ASIN: idNameASIN, DurationSec: 18000, CoverURL: "c"}
	right := metadata.BookMetadata{Title: "Batman: Year One", Author: idAuthor, ASIN: "B0YEARONE1", DurationSec: 36000, CoverURL: "c"}

	byName := idSearch(t, nameIDBook(&database.NameIdentifiers{ASIN: idNameASIN, ASINSource: "file_name"}),
		SearchOptions{}, idTitle, []metadata.BookMetadata{right}, &wrong, nil)
	byTitle := idSearch(t, nameIDBook(nil), SearchOptions{}, idTitle, []metadata.BookMetadata{right, wrong}, nil, nil)

	cn := candidateByASIN(t, byName.resp, idNameASIN)
	ct := candidateByASIN(t, byTitle.resp, idNameASIN)
	assert.Equal(t, SearchQuerySourceASINFileName, cn.SearchQuerySource)
	assert.InDelta(t, ct.Score, cn.Score, 1e-9, "an identifier answer must score as the same title answer")
	assert.Less(t, cn.Score, 1.0)
	assert.False(t, hasStep(cn, "asin_match"), "no ASIN floor or boost for a name's ASIN")
	require.NotEmpty(t, byName.resp.Results)
	assert.Equal(t, "B0YEARONE1", byName.resp.Results[0].ASIN, "the name's ASIN outranked the book")
}

// Even when a name's ASIN names the right book, it earns no ASIN multiplier
// and no first-place tier: the answer scores exactly as the same answer a
// title question found, so the apply gate sees the title evidence alone.
func TestIdentifierStage_AgreeingNameASINGetsNoBoost(t *testing.T) {
	right := metadata.BookMetadata{Title: "Batman: Year One", Author: idAuthor, ASIN: idNameASIN, DurationSec: 36000, CoverURL: "c"}
	byName := idSearch(t, nameIDBook(&database.NameIdentifiers{ASIN: idNameASIN, ASINSource: "folder_name"}),
		SearchOptions{}, idTitle, nil, &right, nil)
	byTitle := idSearch(t, nameIDBook(nil), SearchOptions{}, idTitle, []metadata.BookMetadata{right}, nil, nil)
	cn := candidateByASIN(t, byName.resp, idNameASIN)
	ct := candidateByASIN(t, byTitle.resp, idNameASIN)
	assert.InDelta(t, ct.Score, cn.Score, 1e-9, "a name's ASIN must not boost its answer")
	assert.False(t, hasStep(cn, "asin_match"))
}

// An ASIN read out of a stand-in query (a folder named by an ASIN) is looked
// up but is no proof: no "Direct ASIN match" floor. A person typing the same
// ASIN as the whole query keeps it.
func TestSearch_StandInASINIsEvidenceTypedASINIsProof(t *testing.T) {
	odd := metadata.BookMetadata{Title: "Arkham Asylum", Author: "Jeremiah Arkham", ASIN: idNameASIN, DurationSec: 1, CoverURL: "c"}
	for _, tc := range []struct {
		name      string
		opts      SearchOptions
		wantFloor bool
	}{
		{"folder stand-in", SearchOptions{StandInSource: "folder_title", StandInQuery: idNameASIN}, false},
		// The batch fetch with the transcript-first flag off, and the provider
		// fallback, search a folder stand-in without naming it.
		{"unnamed batch stand-in", SearchOptions{}, false},
		{"person-initiated but a named stand-in",
			SearchOptions{BypassProviderThrottle: true, StandInSource: "file_stem", StandInQuery: idNameASIN}, false},
		{"typed by a person", SearchOptions{BypassProviderThrottle: true}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			book := &database.Book{ID: "bat-2", Title: "Track 01"}
			run := idSearch(t, book, tc.opts, idNameASIN, nil, &odd, nil)
			c := candidateByASIN(t, run.resp, idNameASIN)
			assert.Equal(t, tc.wantFloor, hasStep(c, "asin_match"), "Direct ASIN match step")
		})
	}
}

// The ladder's StandInSource stamp does not overwrite an identifier source.
func TestIdentifierStage_SourceSurvivesTheStandInStamp(t *testing.T) {
	book := nameIDBook(&database.NameIdentifiers{ASIN: idNameASIN, ASINSource: "folder_name"})
	run := idSearch(t, book, SearchOptions{StandInSource: "transcribed_title", StandInQuery: idTitle}, idTitle,
		[]metadata.BookMetadata{{Title: "Batman: Hush", Author: "Jeph Loeb", ASIN: "B0HUSH0001", DurationSec: 30000, CoverURL: "c"}},
		&metadata.BookMetadata{Title: "Batman: Year One", Author: idAuthor, ASIN: idNameASIN, DurationSec: 36000, CoverURL: "c"},
		nil)
	assert.Equal(t, SearchQuerySourceASINFolderName, candidateByASIN(t, run.resp, idNameASIN).SearchQuerySource)
	assert.Equal(t, "transcribed_title", candidateByASIN(t, run.resp, "B0HUSH0001").SearchQuerySource)
}

// A later ladder rung does not repeat the identifier questions.
func TestIdentifierStage_NotAskedOnALaterRung(t *testing.T) {
	book := nameIDBook(&database.NameIdentifiers{ASIN: idNameASIN, ASINSource: "folder_name"})
	run := idSearch(t, book, SearchOptions{LadderRung: true, StandInSource: "folder_title", StandInQuery: idTitle}, idTitle,
		nil, &metadata.BookMetadata{Title: "Batman: Year One", Author: idAuthor, ASIN: idNameASIN}, nil)
	for _, e := range run.log.all() {
		assert.False(t, strings.HasPrefix(e, "asin:") || strings.HasPrefix(e, "dump:") || strings.HasPrefix(e, "ctx:"),
			"a later rung asked an identifier question: %s", e)
	}
}

// The ASIN of a name is not asked when the book has its own ASIN: the own
// ASIN has its authoritative lookup, and a name never stands in for it.
func TestIdentifiersFor_OwnASINWins(t *testing.T) {
	own := "B0WAYNE001"
	b := nameIDBook(&database.NameIdentifiers{ASIN: idNameASIN, ASINSource: "file_name"})
	b.ASIN = &own
	assert.Empty(t, identifiersFor(b, idTitle).asin)
	b.ASIN = nil
	assert.Equal(t, idNameASIN, identifiersFor(b, idTitle).asin)
	// A query that carries an ASIN already has its lookup.
	assert.Empty(t, identifiersFor(b, "Year One B0ARKHAM11").asin)
	// A bad own ISBN is not asked; the name's valid one is.
	bad := "9780000000018"
	b.ISBN13 = &bad
	b.NameIdentifiers.ISBN13, b.NameIdentifiers.ISBNSource = idISBN13, "folder_name"
	ids := identifiersFor(b, idTitle)
	assert.Equal(t, idISBN13, ids.isbn13)
	assert.Equal(t, SearchQuerySourceISBNFolderName, ids.isbnFrom)
}

// Fingerprint: a book with no identifier keeps its fingerprint; one with an
// identifier gets a new one, and a row fetched before it reads as
// fingerprintPrior (candidates valid, "nothing found" re-asked) and is
// reported for the capped re-ask.
func TestSearchFingerprint_IdentifierQuestions(t *testing.T) {
	plain := nameIDBook(nil)
	svc := fanoutHarness(t, plain)
	in := svc.resolveSearchInputs(plain, idTitle, idAuthor, "")
	assert.Equal(t, in.withoutIdentifiers().fingerprint(plain.Title), in.fingerprint(plain.Title),
		"a book with no identifier must keep its fingerprint")
	assert.False(t, svc.SearchFingerprintBeforeIdentifiers(in.fingerprint(plain.Title), plain, idTitle, idAuthor))

	named := nameIDBook(&database.NameIdentifiers{ASIN: idNameASIN, ASINSource: "folder_name"})
	svc2 := fanoutHarness(t, named)
	in2 := svc2.resolveSearchInputs(named, idTitle, idAuthor, "")
	before := in2.withoutIdentifiers().fingerprint(named.Title)
	assert.NotEqual(t, before, in2.fingerprint(named.Title))
	assert.Equal(t, fingerprintCurrent, svc2.matchSearchFingerprint(in2.fingerprint(named.Title), named, idTitle, idAuthor, ""))
	assert.Equal(t, fingerprintPrior, svc2.matchSearchFingerprint(before, named, idTitle, idAuthor, ""))
	assert.True(t, svc2.SearchFingerprintBeforeIdentifiers(before, named, idTitle, idAuthor))
	assert.False(t, svc2.SearchFingerprintCurrent(before, named, idTitle, idAuthor))
	// An author credit the 2026-10-06 rules clean reads differently before
	// them, so only the identifier rule can match the row fetched before the
	// identifier questions.
	const tagged = "Bruce Wayne [GOTHAM]"
	in3 := svc2.resolveSearchInputs(named, idTitle, tagged, "")
	before3 := in3.withoutIdentifiers().fingerprint(named.Title)
	pre := svc2.resolveSearchInputsWith(named, idTitle, tagged, "", &resolveOpts{prePR: true})
	require.NotEqual(t, pre.fingerprintWith(named.Title, false), before3, "fixture: the pre-2026-10-06 reading must differ")
	assert.Equal(t, fingerprintPrior, svc2.matchSearchFingerprint(before3, named, idTitle, tagged, ""))
}

// An ASIN a ripper wrote into the file's tags is asked like a name's, and the
// candidate says where it came from.
func TestIdentifierStage_FileTagASINIsRecorded(t *testing.T) {
	book := nameIDBook(&database.NameIdentifiers{ASIN: idNameASIN, ASINSource: "file_tag"})
	run := idSearch(t, book, SearchOptions{}, idTitle, nil,
		&metadata.BookMetadata{Title: "Batman: Year One", Author: idAuthor, ASIN: idNameASIN, DurationSec: 36000, CoverURL: "c"}, nil)
	assert.Equal(t, SearchQuerySourceASINFileTag, candidateByASIN(t, run.resp, idNameASIN).SearchQuerySource)
	assert.True(t, IsIdentifierSource(SearchQuerySourceASINFileTag))
}
