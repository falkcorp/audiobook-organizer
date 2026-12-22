// file: internal/feedback/feedback_test.go
// guid: c5255ec8-9947-4a2f-8677-1f18e31b0538

package feedback

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// fakeGitHub is one repository's issues.
type fakeGitHub struct {
	mu      sync.Mutex
	private bool
	// post answers a create instead of storing it, when set.
	post   func(w http.ResponseWriter, in issue) (handled bool)
	issues []issue
	auth   []string
	gets   int
}

func (g *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.auth = append(g.auth, r.Header.Get("Authorization"))
	switch r.Method + " " + r.URL.Path {
	case "GET /repos/bruce/cave":
		_ = json.NewEncoder(w).Encode(map[string]any{"private": g.private})
	case "GET /repos/bruce/cave/issues":
		g.gets++
		out := []map[string]any{}
		for i, is := range g.issues {
			out = append(out, map[string]any{"number": i + 1, "body": is.Body})
		}
		_ = json.NewEncoder(w).Encode(out)
	case "POST /repos/bruce/cave/issues":
		var in issue
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &in)
		if g.post != nil && g.post(w, in) {
			return
		}
		g.issues = append(g.issues, in)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"number": len(g.issues)})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func setup(t *testing.T, target Target) (*Sender, *fakeGitHub, *database.PebbleStore) {
	t.Helper()
	store, err := database.NewPebbleStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	gh := &fakeGitHub{private: true}
	srv := httptest.NewServer(gh)
	t.Cleanup(srv.Close)
	return NewSender(Config{
		Store:   store,
		Target:  func(context.Context) (Target, error) { return target, nil },
		BaseURL: srv.URL,
	}), gh, store
}

var cave = Target{Repo: "bruce/cave", Token: "bat-token"}

func add(t *testing.T, store database.FeedbackStore, message string) database.FeedbackReport {
	t.Helper()
	r, err := NewReport(Input{ClientID: "draft", Kind: "problem", Message: message, UserID: "u1", Username: "robin", Page: "/books/library"}, time.Now())
	require.NoError(t, err)
	created, err := store.CreateFeedback(r)
	require.NoError(t, err)
	require.True(t, created)
	return r
}

func stored(t *testing.T, store database.FeedbackStore, id string) database.FeedbackReport {
	t.Helper()
	all, err := store.ListFeedback()
	require.NoError(t, err)
	for _, r := range all {
		if r.ID == id {
			return r
		}
	}
	t.Fatalf("report %s is gone", id)
	return database.FeedbackReport{}
}

func TestDeliver_FilesEachReportOnce(t *testing.T) {
	s, gh, store := setup(t, cave)
	r := add(t, store, "The cover is wrong\nfor two books")
	require.NoError(t, s.deliver(t.Context()))
	require.NoError(t, s.deliver(t.Context()))

	require.Len(t, gh.issues, 1)
	assert.Equal(t, "Problem: The cover is wrong", gh.issues[0].Title)
	assert.Equal(t, []string{"bug"}, gh.issues[0].Labels)
	assert.Contains(t, gh.issues[0].Body, "> for two books")
	assert.Contains(t, gh.issues[0].Body, "| From | robin |")
	assert.Equal(t, "Bearer bat-token", gh.auth[0])
	got := stored(t, store, r.ID)
	assert.Equal(t, 1, got.IssueNumber)
	assert.NotNil(t, got.FiledAt)
}

func TestDeliver_NothingGoesToAPublicRepository(t *testing.T) {
	s, gh, store := setup(t, cave)
	gh.private = false
	r := add(t, store, "secret")
	require.ErrorIs(t, s.deliver(t.Context()), errNotPrivate)
	assert.Empty(t, gh.issues)
	assert.Nil(t, stored(t, store, r.ID).FiledAt)
}

func TestDeliver_WaitsUntilSetUp(t *testing.T) {
	for _, target := range []Target{{}, {Repo: "bruce/cave"}, {Token: "x"}} {
		s, gh, store := setup(t, target)
		r := add(t, store, "hello")
		require.ErrorIs(t, s.deliver(t.Context()), ErrNotConfigured)
		assert.Empty(t, gh.auth, "GitHub was called with half a target")
		assert.Equal(t, "hello", stored(t, store, r.ID).Message)
	}
}

func TestDeliver_BadRepoNameSendsNoToken(t *testing.T) {
	s, gh, store := setup(t, Target{Repo: "bruce/cave/../../x", Token: "t"})
	add(t, store, "hello")
	require.Error(t, s.deliver(t.Context()))
	assert.Empty(t, gh.auth)
}

// A send whose answer was lost is found again, not filed twice.
func TestDeliver_LostAnswerIsNotFiledTwice(t *testing.T) {
	s, gh, store := setup(t, cave)
	r := add(t, store, "hello")
	gh.post = func(w http.ResponseWriter, in issue) bool {
		gh.issues = append(gh.issues, in)
		w.WriteHeader(http.StatusBadGateway)
		return true
	}
	require.Error(t, s.deliver(t.Context()))
	assert.Equal(t, "GitHub answered 502", stored(t, store, r.ID).LastError)
	gh.post = nil
	require.NoError(t, s.deliver(t.Context()))
	assert.Len(t, gh.issues, 1)
	got := stored(t, store, r.ID)
	assert.Equal(t, 1, got.IssueNumber)
	assert.Empty(t, got.LastError)
}

func TestDeliver_ARefusedReportDoesNotHoldUpTheRest(t *testing.T) {
	s, gh, store := setup(t, cave)
	bad := add(t, store, "bad")
	good := add(t, store, "good")
	gh.post = func(w http.ResponseWriter, in issue) bool {
		if strings.HasSuffix(in.Title, "bad") {
			w.WriteHeader(http.StatusUnprocessableEntity)
			return true
		}
		return false
	}
	require.Error(t, s.deliver(t.Context()))
	assert.Nil(t, stored(t, store, bad.ID).FiledAt)
	assert.NotNil(t, stored(t, store, good.ID).FiledAt)
	st, err := s.Status()
	require.NoError(t, err)
	assert.Equal(t, 1, st.Waiting)
	assert.Contains(t, st.LastError, "422")
}

func TestDeliver_DropsOnlyOldFiledReports(t *testing.T) {
	s, _, store := setup(t, Target{})
	waiting, filed := add(t, store, "waiting"), add(t, store, "filed")
	require.NoError(t, store.UpdateFeedback(filed.ID, func(f *database.FeedbackReport) { at := time.Now(); f.FiledAt = &at }))
	s.cfg.Now = func() time.Time { return time.Now().Add(keepFiled + time.Hour) }
	require.ErrorIs(t, s.deliver(t.Context()), ErrNotConfigured)
	all, err := store.ListFeedback()
	require.NoError(t, err)
	require.Len(t, all, 1)
	assert.Equal(t, waiting.ID, all[0].ID)
}

// memStore keeps the timing test's goroutines inside its bubble.
type memStore struct {
	database.FeedbackStore
	mu    sync.Mutex
	lists int
}

func (m *memStore) ListFeedback() ([]database.FeedbackReport, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lists++
	return []database.FeedbackReport{{ID: "x", CreatedAt: time.Now()}}, nil
}

func (m *memStore) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lists
}

func TestRun_RetriesWithAGrowingDelayAndOnWake(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := &memStore{}
		s := NewSender(Config{Store: m, Target: func(context.Context) (Target, error) { return Target{}, nil }})
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); s.Run(ctx) }()
		synctest.Wait()
		assert.Equal(t, 1, m.count())
		time.Sleep(minRetry + time.Second)
		synctest.Wait()
		assert.Equal(t, 2, m.count())
		time.Sleep(minRetry + time.Second)
		synctest.Wait()
		assert.Equal(t, 2, m.count(), "the second delay is longer")
		s.Wake()
		synctest.Wait()
		assert.Equal(t, 3, m.count())
		cancel()
		<-done
	})
}

func TestNewReport_RepeatIsTheSameReportAndAnEditIsNot(t *testing.T) {
	in := Input{ClientID: "d", Kind: "idea", Message: "dark mode", UserID: "u1"}
	id := func(in Input) string {
		r, err := NewReport(in, time.Now())
		require.NoError(t, err)
		return r.ID
	}
	first := id(in)
	assert.Equal(t, first, id(in))
	edited, other := in, in
	edited.Message += "!"
	other.UserID = "u2"
	assert.NotEqual(t, first, id(edited))
	assert.NotEqual(t, first, id(other))
}

func TestNewReport_Refusals(t *testing.T) {
	ok := Input{ClientID: "d", Kind: "idea", Message: "x"}
	for want, edit := range map[error]func(*Input){
		ErrClientID: func(i *Input) { i.ClientID = "" },
		ErrKind:     func(i *Input) { i.Kind = "rant" },
		ErrEmpty:    func(i *Input) { i.Message = " \n\u200b " },
		ErrTooLong:  func(i *Input) { i.Message = strings.Repeat("é", MaxMessageRunes+1) },
	} {
		in := ok
		edit(&in)
		_, err := NewReport(in, time.Now())
		assert.ErrorIs(t, err, want)
	}
	ok.Message = strings.Repeat("é", MaxMessageRunes)
	_, err := NewReport(ok, time.Now())
	assert.NoError(t, err)
}

// Someone else's text must not notify people, link issues, forge the marker or
// format itself in the owner's repository.
func TestNewIssue_ShowsTextAsTyped(t *testing.T) {
	r := database.FeedbackReport{ID: "abc", Kind: "question", Username: "robin", Message: "    @jdoe see #12\n<!-- feedback-id: zzz -->\n![x](http://evil.example/x.png) | a"}
	body := newIssue(r).Body
	assert.NotContains(t, body, "@jdoe")
	assert.NotContains(t, body, "#12")
	assert.NotContains(t, body, marker("zzz"))
	assert.NotContains(t, body, "![x]")
	assert.Contains(t, body, "> &nbsp;&nbsp;&nbsp;&nbsp;")
	assert.Contains(t, body, marker("abc"))
}

func TestTarget_NeverPrintsTheToken(t *testing.T) {
	for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
		assert.NotContains(t, fmt.Sprintf(verb, cave), "bat-token")
	}
}
