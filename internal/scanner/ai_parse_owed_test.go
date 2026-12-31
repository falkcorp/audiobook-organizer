// file: internal/scanner/ai_parse_owed_test.go
// guid: 201069ad-9859-43a6-ba47-ee5a267afdbf

package scanner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/books/aitypes"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	coreai "github.com/falkcorp/mediacore/integrations/ai"
)

// switchParser answers with a narrator, or fails with err while it is set. Its
// first failOnce calls fail with onceErr.
type switchParser struct {
	err      error
	onceErr  error
	failOnce int
	calls    int
	asked    []string
	before   func()
}

func (p *switchParser) IsEnabled() bool { return true }

func (p *switchParser) ParseBatch(_ context.Context, names []string) ([]*aitypes.ParsedMetadata, error) {
	p.calls++
	p.asked = append(p.asked, names...)
	if p.before != nil {
		p.before()
	}
	if p.calls <= p.failOnce {
		return nil, p.onceErr
	}
	if p.err != nil {
		return nil, p.err
	}
	out := make([]*aitypes.ParsedMetadata, len(names))
	for i := range out {
		out[i] = &aitypes.ParsedMetadata{Series: "Knightfall", Narrator: "Alfred Pennyworth", Confidence: "high"}
	}
	return out, nil
}

var errOutage = errors.New("dial tcp: connection refused")

type owedRig struct {
	t     *testing.T
	store database.Store
	p     *switchParser
}

func newOwedRig(t *testing.T) *owedRig {
	withAIParseBatchConfig(t, 8, 90, 1)
	withNoSplitDelay(t)
	r := &owedRig{t: t, store: aiSaveStore(t), p: &switchParser{err: errOutage}}
	SetAIParser(r.p)
	t.Cleanup(func() { SetAIParser(nil) })
	return r
}

func (r *owedRig) book(b database.Book) AIParseCandidate {
	r.t.Helper()
	b.FilePath = filepath.Join(r.t.TempDir(), "gotham.m4b")
	require.NoError(r.t, os.WriteFile(b.FilePath, []byte("audio"), 0o600))
	row, err := r.store.CreateBook(&b)
	require.NoError(r.t, err)
	return AIParseCandidate{ID: row.ID, FilePath: row.FilePath, Title: row.Title}
}

func (r *owedRig) run(cands ...AIParseCandidate) AIPhaseSummary {
	r.t.Helper()
	s, err := RunAIParseForBooks(r.t.Context(), cands, logger.New("test"))
	require.NoError(r.t, err)
	return s
}

func (r *owedRig) owed(id string) *aiParseOwed {
	r.t.Helper()
	raw, err := r.store.GetRaw(aiParseOwedKey(id))
	require.NoError(r.t, err)
	if len(raw) == 0 {
		return nil
	}
	var o aiParseOwed
	require.NoError(r.t, json.Unmarshal(raw, &o))
	return &o
}

// A book no endpoint answered is kept, unstamped, and parsed by the next run
// that is started with no books. No later scan would ask about it.
func TestOwedAIParse_KeptThroughAnOutageThenParsed(t *testing.T) {
	r := newOwedRig(t)
	c := r.book(database.Book{Title: "Gotham"})

	s := r.run(c)
	require.False(t, s.Owed)
	require.Equal(t, 1, s.BooksOwed)
	require.Contains(t, s.String(), "1 book(s) will be asked about again later")
	require.NotNil(t, r.owed(c.ID))
	has, err := HasOwedAIParse()
	require.NoError(t, err)
	require.True(t, has)
	row, err := r.store.GetBookByID(c.ID)
	require.NoError(t, err)
	require.Nil(t, row.LastScanMtime, "a book nobody parsed got the scan stamp")

	r.p.err = nil
	s = r.run()
	require.True(t, s.Owed)
	require.Equal(t, 1, s.BooksParsed)
	require.Zero(t, s.BooksOwed)
	require.Nil(t, r.owed(c.ID))
	row, err = r.store.GetBookByID(c.ID)
	require.NoError(t, err)
	require.Equal(t, "Alfred Pennyworth", *row.Narrator)
	require.NotNil(t, row.LastScanMtime, "a parsed book got no scan stamp")

	calls := r.p.calls
	require.Zero(t, r.run().BooksNominated)
	require.Equal(t, calls, r.p.calls, "the AI was asked with nothing owed")
}

// A parse that succeeds through a queued run also clears an older record.
func TestOwedAIParse_QueuedRunClearsTheRecord(t *testing.T) {
	r := newOwedRig(t)
	c := r.book(database.Book{Title: "Gotham"})
	r.run(c)
	r.p.err = nil
	r.run(c)
	require.Nil(t, r.owed(c.ID))
}

// Records that no longer apply go without a call to the AI.
func TestOwedAIParse_StaleRecordsAreDropped(t *testing.T) {
	r := newOwedRig(t)
	author, err := r.store.CreateAuthor("Doug Moench")
	require.NoError(t, err)
	series, err := r.store.CreateSeries("Batman", &author.ID)
	require.NoError(t, err)

	complete := r.book(database.Book{Title: "Gotham One"})
	trashed := r.book(database.Book{Title: "Gotham Two"})
	cleared := r.book(database.Book{Title: "Gotham Three", Narrator: new("Selina Kyle")})
	kept := r.book(database.Book{Title: "Gotham Four"})
	r.run(complete, trashed, cleared, kept)
	require.Equal(t, 4, func() (n int) {
		for _, c := range []AIParseCandidate{complete, trashed, cleared, kept} {
			if r.owed(c.ID) != nil {
				n++
			}
		}
		return n
	}())

	edit := func(id string, f func(*database.Book)) {
		_, err := r.store.ModifyBook(id, func(b *database.Book) error { f(b); return nil })
		require.NoError(t, err)
	}
	edit(complete.ID, func(b *database.Book) { b.AuthorID, b.SeriesID = &author.ID, &series.ID })
	edit(trashed.ID, func(b *database.Book) { b.MarkedForDeletion = new(true) })
	edit(cleared.ID, func(b *database.Book) { b.Narrator = nil })

	r.p.err = nil
	s := r.run()
	require.Equal(t, 1, s.BooksNominated)
	for _, c := range []AIParseCandidate{complete, trashed, cleared, kept} {
		require.Nil(t, r.owed(c.ID))
	}
	row, err := r.store.GetBookByID(cleared.ID)
	require.NoError(t, err)
	require.Nil(t, row.Narrator, "a field somebody cleared was filled in again")
}

// An outage costs a book nothing however long it lasts; a book that gets no
// answer while others do is dropped after maxAIParseOwedAttempts runs.
func TestOwedAIParse_AttemptsCountOnlyWhileTheAIAnswers(t *testing.T) {
	r := newOwedRig(t)
	c := r.book(database.Book{Title: "Gotham"})
	for range maxAIParseOwedAttempts + 2 {
		r.run(c)
	}
	require.Zero(t, r.owed(c.ID).Attempts)

	settle := func() AIPhaseSummary {
		s := AIPhaseSummary{BatchesOK: 1, unanswered: []aiUnanswered{{index: 0, asked: true}}}
		settleAIParse(t.Context(), []AIParseCandidate{c}, &s, logger.New("test"))
		return s
	}
	for n := 1; n < maxAIParseOwedAttempts; n++ {
		require.Equal(t, 1, settle().BooksOwed)
		require.Equal(t, n, r.owed(c.ID).Attempts)
	}
	s := settle()
	require.Equal(t, 1, s.BooksDropped)
	require.Nil(t, r.owed(c.ID))
}

// A cancelled run defers nothing new; one past its time limit does.
func TestOwedAIParse_CancelDefersNothing(t *testing.T) {
	r := newOwedRig(t)
	c := r.book(database.Book{Title: "Gotham"})
	ctx, cancel := context.WithCancel(t.Context())
	r.p.before = cancel
	_, err := RunAIParseForBooks(ctx, []AIParseCandidate{c}, logger.New("test"))
	require.NoError(t, err)
	require.Nil(t, r.owed(c.ID))

	dctx, dcancel := context.WithTimeout(t.Context(), time.Nanosecond)
	defer dcancel()
	<-dctx.Done()
	r.p.before = nil
	_, err = RunAIParseForBooks(dctx, []AIParseCandidate{c}, logger.New("test"))
	require.NoError(t, err)
	require.NotNil(t, r.owed(c.ID))
}

// The scan's own AI phase, used when nothing can queue one, records them too.
func TestOwedAIParse_InlinePhase(t *testing.T) {
	r := newOwedRig(t)
	c := r.book(database.Book{Title: "Gotham"})
	books := []Book{{FilePath: "/elsewhere/not-nominated.m4b"}, {FilePath: c.FilePath, Title: c.Title, createdRowID: c.ID}}
	s := runInlineAIParse(t.Context(), r.p, books, []int{1}, logger.New("test"))
	require.Equal(t, 1, s.BooksOwed)
	require.NotNil(t, r.owed(c.ID))
}

// The limit takes the least-asked, longest-waiting books first.
func TestOwedAIParse_LimitAndOrder(t *testing.T) {
	r := newOwedRig(t)
	var ids []string
	for i, attempts := range []int{2, 0, 0} {
		c := r.book(database.Book{Title: fmt.Sprintf("Gotham %d", i)})
		raw, err := json.Marshal(aiParseOwed{Book: c, Attempts: attempts, Since: time.Unix(int64(100-i), 0)})
		require.NoError(t, err)
		require.NoError(t, r.store.SetRaw(aiParseOwedKey(c.ID), raw))
		ids = append(ids, c.ID)
	}
	got, left, err := loadOwedAIParse(getStore(), 2, logger.New("test"))
	require.NoError(t, err)
	require.Equal(t, 1, left)
	require.Len(t, got, 2)
	require.Equal(t, []string{ids[2], ids[1]}, []string{got[0].ID, got[1].ID})
}

// A batch that finds every endpoint in a short cooldown waits it out and asks
// again; a long one still ends the phase.
func TestRunAIBatchPhase_WaitsOutAShortCooldown(t *testing.T) {
	for _, c := range []struct {
		name  string
		until time.Duration
		calls int
		ok    int
	}{{"short", 20 * time.Millisecond, 2, 1}, {"quota", 30 * time.Minute, 1, 0}} {
		t.Run(c.name, func(t *testing.T) {
			r := newOwedRig(t)
			r.p.err, r.p.failOnce = nil, 1
			r.p.onceErr = fmt.Errorf("parse: %w", &coreai.NoCapableEndpointError{
				Refusals: []coreai.Refusal{{Reason: "off"}, {Until: time.Now().Add(c.until)}}})
			s := r.run(r.book(database.Book{Title: "Gotham"}))
			require.Equal(t, c.calls, r.p.calls)
			require.Equal(t, c.ok, s.BooksParsed)
			require.Equal(t, c.ok == 0, s.AbortedPermanent)
			require.Equal(t, 1-c.ok, s.BooksOwed)
		})
	}
}
