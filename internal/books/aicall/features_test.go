// file: internal/books/aicall/features_test.go
// guid: 71dfd527-5bda-4203-b9d2-7d30c7e3b5e1

package aicall

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/books/aiprompts"
	"github.com/falkcorp/audiobook-organizer/internal/books/aitypes"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/mediacore/coretest"
	"github.com/falkcorp/mediacore/integrations/ai"
)

// HEAD's clients satisfy the interfaces the layer implements, so the flip can
// re-type each caller to the interface first and swap the value after.
var (
	_ TextEmbedder = (*Embedder)(nil)
)

// oneText is a harness with one FakeAI endpoint serving books' text work with
// model "batmodel" and the given declared features.
func oneText(t *testing.T, o harnessOptions, features ...ai.Feature) (*harness, *coretest.FakeAI) {
	f := coretest.NewFakeAI()
	return newHarness(t, o, endpoint{name: "cave", set: textEndpoint("batmodel", features...), fake: f}), f
}

func reply(s string) coretest.FakeAIStep { return coretest.FakeAIStep{Text: s} }

// lastText is the text request of f's last call.
func lastText(t *testing.T, f *coretest.FakeAI) coretest.FakeAICall {
	t.Helper()
	calls := f.Calls()
	if len(calls) == 0 {
		t.Fatal("the endpoint received no call")
	}
	return calls[len(calls)-1]
}

func userText(c coretest.FakeAICall) string {
	var b strings.Builder
	for _, m := range c.Text.Messages {
		for _, p := range m.Parts {
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

// mapCache is a ParseCache.
type mapCache struct {
	mu sync.Mutex
	m  map[string]*aitypes.ParsedMetadata
}

func (c *mapCache) Get(k string) (*aitypes.ParsedMetadata, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.m[k]
	return v, ok
}

func (c *mapCache) Set(k string, v *aitypes.ParsedMetadata) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.m[k] = v
}

// ParseFilename sends HEAD's prompt, in json mode, with HEAD's token limit, to
// the endpoint's model, and decodes the reply with HEAD's lenient decoder (a
// year sent as a string is a year). A repeat is served from the cache.
func TestParseFilename_HEADPromptAndDecoder(t *testing.T) {
	h, f := oneText(t, harnessOptions{layer: Options{Cache: &mapCache{m: map[string]*aitypes.ParsedMetadata{}}}})
	f.ScriptText(reply(`{"title":"Year One","author":"Frank Miller","year":"1987","confidence":"high"}`))
	got, err := h.l.ParseFilename(context.Background(), "Frank Miller - Year One (1987).m4b")
	if err != nil {
		t.Fatal(err)
	}
	if got.Title != "Year One" || got.Author != "Frank Miller" || got.Year != 1987 {
		t.Fatalf("parsed %+v", got)
	}
	c := lastText(t, f)
	if c.Model != "batmodel" || c.Text.System != aiprompts.FilenameParseSystem ||
		c.Text.Output.Kind != ai.OutputJSONObject || c.Text.MaxOutputTokens != aiprompts.FilenameParseMaxTokens {
		t.Errorf("request: model %q, system HEAD's %v, output %v, max %d", c.Model,
			c.Text.System == aiprompts.FilenameParseSystem, c.Text.Output.Kind, c.Text.MaxOutputTokens)
	}
	if userText(c) != aiprompts.FilenameParseUser("Frank Miller - Year One (1987).m4b") {
		t.Errorf("user turn %q", userText(c))
	}
	if _, err := h.l.ParseFilename(context.Background(), "Frank Miller - Year One (1987).m4b"); err != nil {
		t.Fatal(err)
	}
	if n := f.CallCount(ai.KindText); n != 1 {
		t.Errorf("a cached parse reached the endpoint: %d calls", n)
	}
}

func TestParseAudiobook_SendsTheFacts(t *testing.T) {
	h, f := oneText(t, harnessOptions{})
	f.ScriptText(reply(`{"title":"The Killing Joke","author":"Alan Moore","confidence":"medium"}`))
	abc := aitypes.AudiobookContext{FilePath: "/lib/Alan Moore/The Killing Joke", Title: "Killing Joke", FileCount: 3, TotalDuration: 7260}
	got, err := h.l.ParseAudiobook(context.Background(), abc)
	if err != nil || got.Title != "The Killing Joke" {
		t.Fatalf("parsed %+v, %v", got, err)
	}
	c := lastText(t, f)
	if c.Text.System != aiprompts.AudiobookParseSystem || userText(c) != aiprompts.AudiobookParseUser(abc.Facts()) {
		t.Errorf("request is not HEAD's: %q", userText(c))
	}
	if !strings.Contains(userText(c), "Total duration: 2h 1m") || !strings.Contains(userText(c), "File count: 3 files") {
		t.Errorf("facts missing from %q", userText(c))
	}
}

// A batch reply with the wrong number of results is HEAD's typed failure (the
// scanner splits on it); a batch over the ceiling is refused before any call.
func TestParseBatch_CountAndCeiling(t *testing.T) {
	h, f := oneText(t, harnessOptions{})
	names := []string{"Gotham Central 1.mp3", "Gotham Central 2.mp3"}
	f.ScriptText(reply(`{"results":[{"title":"Gotham Central","series_number":1}]}`),
		reply(`{"results":[{"title":"Gotham Central","series_number":1},{"title":"Gotham Central","series_number":"2"}]}`))
	_, err := h.l.ParseBatch(context.Background(), names)
	var rpe *aitypes.ReplyParseError
	var rce *aitypes.ResultCountError
	if !errors.As(err, &rpe) || !errors.As(err, &rce) || rce.Got != 1 || rce.Expected != 2 {
		t.Fatalf("short reply: %v", err)
	}
	got, err := h.l.ParseBatch(context.Background(), names)
	if err != nil || len(got) != 2 || got[1].SeriesNum != 2 {
		t.Fatalf("batch %+v, %v", got, err)
	}
	if c := lastText(t, f); c.Text.System != aiprompts.BatchParseSystem || userText(c) != aiprompts.BatchParseUser(names) {
		t.Errorf("batch request is not HEAD's")
	}
	before := f.CallCount(ai.KindText)
	if _, err := h.l.ParseBatch(context.Background(), make([]string, config.AIParseBatchSizeCeiling+1)); err == nil {
		t.Fatal("a batch over the ceiling was accepted")
	}
	if f.CallCount(ai.KindText) != before {
		t.Fatal("a batch over the ceiling reached the endpoint")
	}
}

// Cover art needs a vision endpoint: without one the call names the missing
// feature and sends nothing; with one the image goes as an image part.
func TestParseCoverArt_NeedsVision(t *testing.T) {
	h, f := oneText(t, harnessOptions{})
	_, err := h.l.ParseCoverArt(context.Background(), []byte("png"), "image/png")
	if !errors.Is(err, ai.ErrNoCapableEndpoint) || f.CallCount(ai.KindText) != 0 {
		t.Fatalf("no vision endpoint: %v, %d calls", err, f.CallCount(ai.KindText))
	}
	h, f = oneText(t, harnessOptions{}, ai.FeatureVision)
	f.ScriptText(reply(`{"title":"Hush","author":"Jeph Loeb"}`))
	got, err := h.l.ParseCoverArt(context.Background(), []byte("png"), "image/png")
	if err != nil || got.Title != "Hush" {
		t.Fatalf("cover %+v, %v", got, err)
	}
	parts := lastText(t, f).Text.Messages[0].Parts
	if len(parts) != 2 || parts[0].Image == nil || parts[0].Image.MIME != "image/png" || parts[1].Text != aiprompts.CoverArtUserText {
		t.Fatalf("parts %+v", parts)
	}
}

// An empty or undecodable reply is a *ReplyParseError, as HEAD's is, so the
// scanner's classifier treats it the same.
func TestReplyFailuresAreReplyParseErrors(t *testing.T) {
	h, f := oneText(t, harnessOptions{})
	f.ScriptText(reply(""), reply("not json"))
	var rpe *aitypes.ReplyParseError
	if _, err := h.l.ParseFilename(context.Background(), "a"); !errors.As(err, &rpe) {
		t.Errorf("empty reply: %v", err)
	}
	if _, err := h.l.ReviewAuthorDuplicates(context.Background(), []aitypes.AuthorDedupInput{{CanonicalName: "Bruce Wayne"}}); !errors.As(err, &rpe) {
		t.Errorf("undecodable reply: %v", err)
	}
}

func TestAuthorReviewAndDiscovery(t *testing.T) {
	h, f := oneText(t, harnessOptions{})
	f.ScriptText(reply(`{"suggestions":[{"group_index":0,"action":"merge","canonical_name":"J. R. R. Tolkien"}]}`),
		reply(`{"suggestions":[{"author_ids":[1,2],"action":"merge","canonical_name":"Selina Kyle"}]}`))
	rev, err := h.l.ReviewAuthorDuplicates(context.Background(), []aitypes.AuthorDedupInput{{CanonicalName: "J.R.R. Tolkien"}})
	if err != nil || len(rev) != 1 || rev[0].Action != "merge" {
		t.Fatalf("review %+v, %v", rev, err)
	}
	if c := lastText(t, f); c.Text.System != aiprompts.AuthorReviewSystem || c.Text.MaxOutputTokens != aiprompts.AuthorReviewMaxTokens {
		t.Error("review request is not HEAD's")
	}
	dis, err := h.l.DiscoverAuthorDuplicates(context.Background(), []aitypes.AuthorDiscoveryInput{{ID: 1, Name: "Selina Kyle"}, {ID: 2, Name: "Kyle, Selina"}})
	if err != nil || len(dis) != 1 || len(dis[0].AuthorIDs) != 2 {
		t.Fatalf("discovery %+v, %v", dis, err)
	}
	if c := lastText(t, f); c.Text.System != aiprompts.AuthorDiscoverySystem || !strings.HasPrefix(userText(c), "Find duplicate authors in this list:") {
		t.Error("discovery request is not HEAD's")
	}
	if got, err := h.l.ReviewAuthorDuplicates(context.Background(), nil); err != nil || got == nil || f.CallCount(ai.KindText) != 2 {
		t.Errorf("an empty review must answer empty without a call: %v, %v", got, err)
	}
}

// The rerank renumbers candidates from 0 and sends them in chunks of 25; a
// failing chunk returns the scores so far with the error.
func TestScoreMetadataCandidates_ChunksAndRenumbers(t *testing.T) {
	h, f := oneText(t, harnessOptions{})
	f.ScriptText(reply(`{"scores":[{"index":0,"score":0.9}]}`), reply(`{"scores":[{"index":25,"score":0.2}]}`))
	cands := make([]aitypes.MetadataLLMCandidate, 30)
	for i := range cands {
		cands[i] = aitypes.MetadataLLMCandidate{Index: 99, Title: fmt.Sprintf("Batman #%d", i)}
	}
	got, err := h.l.ScoreMetadataCandidates(context.Background(), aitypes.MetadataLLMQuery{Title: "Batman"}, cands)
	if err != nil || len(got) != 2 || got[1].Index != 25 {
		t.Fatalf("scores %+v, %v", got, err)
	}
	calls := f.Calls()
	if len(calls) != 2 {
		t.Fatalf("%d calls, want 2 chunks", len(calls))
	}
	var sent struct {
		Candidates []aitypes.MetadataLLMCandidate `json:"candidates"`
	}
	payload := strings.TrimPrefix(userText(calls[1]), "Rank these candidate metadata search results against the query book:\n\n")
	if err := json.Unmarshal([]byte(payload), &sent); err != nil {
		t.Fatal(err)
	}
	if len(sent.Candidates) != 5 || sent.Candidates[0].Index != 25 {
		t.Fatalf("second chunk %+v", sent.Candidates)
	}
	f.ScriptText(reply(`{"scores":[{"index":0,"score":0.9}]}`), reply("nope"))
	got, err = h.l.ScoreMetadataCandidates(context.Background(), aitypes.MetadataLLMQuery{Title: "Batman"}, cands)
	if err == nil || len(got) != 1 {
		t.Fatalf("partial failure: %+v, %v", got, err)
	}
}

// memEmbedCache is a aitypes.EmbeddingCache.
type memEmbedCache struct {
	mu sync.Mutex
	m  map[string][]float32
}

func (c *memEmbedCache) GetCachedEmbedding(hash, model string) ([]float32, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.m[model+"/"+hash], nil
}

func (c *memEmbedCache) PutCachedEmbedding(hash, model string, v []float32) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.m[model+"/"+hash] = v
	return nil
}

// Embeddings go to the endpoint serving the pinned model, misses only, and
// come back in input order; an endpoint on another model is never used.
func TestEmbedder_PinnedModelAndCache(t *testing.T) {
	other, bge := coretest.NewFakeAI(), coretest.NewFakeAI()
	h := newHarness(t, harnessOptions{},
		endpoint{name: "other", set: embedEndpoint("other-model"), fake: other},
		endpoint{name: "bge", priority: 1, set: embedEndpoint("bge-m3"), fake: bge})
	bge.ScriptEmbed(coretest.FakeAIStep{Vectors: [][]float32{{1}, {2}}}, coretest.FakeAIStep{Vectors: [][]float32{{3}}})
	cache := &memEmbedCache{m: map[string][]float32{}}
	e := h.l.Embedder("bge-m3", cache)
	got, err := e.EmbedBatch(context.Background(), []string{"Robin", "Nightwing"})
	if err != nil || len(got) != 2 || got[0][0] != 1 || got[1][0] != 2 {
		t.Fatalf("embed %v, %v", got, err)
	}
	got, err = e.EmbedBatch(context.Background(), []string{"Nightwing", "Oracle", "Robin"})
	if err != nil || got[0][0] != 2 || got[1][0] != 3 || got[2][0] != 1 {
		t.Fatalf("embed with hits %v, %v", got, err)
	}
	if calls := bge.Calls(); len(calls) != 2 || len(calls[1].Embed.Inputs) != 1 || calls[1].Embed.Inputs[0] != "Oracle" {
		t.Fatalf("misses sent: %+v", calls)
	}
	if other.CallCount(ai.KindEmbed) != 0 {
		t.Fatal("an endpoint on another model was used")
	}
	if e.Model() != "bge-m3" {
		t.Errorf("model %q", e.Model())
	}
	if _, err := h.l.Embedder("absent-model", nil).EmbedOne(context.Background(), "Alfred"); !errors.Is(err, ai.ErrNoCapableEndpoint) {
		t.Fatalf("no endpoint serves the pinned model: %v", err)
	}
}

// Through core's real OpenAI-compatible adapter: the layer's request reaches
// an OpenAI-shaped server as a json_object chat completion carrying HEAD's
// prompts, and the server's answer decodes. This is the wire the flip puts
// every books feature on.
func TestParseFilename_OverTheOpenAICompatibleAdapter(t *testing.T) {
	var mu sync.Mutex
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"oracle-7b","object":"model"}]}`)
		case "/v1/chat/completions":
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			_ = json.Unmarshal(body, &got)
			mu.Unlock()
			_, _ = io.WriteString(w, `{"id":"c1","object":"chat.completion","created":1,"model":"oracle-7b",`+
				`"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant",`+
				`"content":"{\"title\":\"The Long Halloween\",\"author\":\"Jeph Loeb\",\"confidence\":\"high\"}"}}],`+
				`"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	h := newHarness(t, harnessOptions{}, endpoint{name: "oracle", set: textEndpoint("oracle-7b"), url: srv.URL + "/v1"})
	m, err := h.l.ParseFilename(context.Background(), "Jeph Loeb - The Long Halloween.m4b")
	if err != nil || m.Title != "The Long Halloween" || m.Author != "Jeph Loeb" {
		t.Fatalf("parsed %+v, %v", m, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if got["model"] != "oracle-7b" || got["max_completion_tokens"] != float64(aiprompts.FilenameParseMaxTokens) {
		t.Errorf("wire body model %v, max %v", got["model"], got["max_completion_tokens"])
	}
	if rf, _ := got["response_format"].(map[string]any); rf["type"] != "json_object" {
		t.Errorf("response_format %v", got["response_format"])
	}
	msgs, _ := got["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("messages %v", got["messages"])
	}
	if sys, _ := msgs[0].(map[string]any); sys["role"] != "system" || sys["content"] != aiprompts.FilenameParseSystem {
		t.Errorf("system message %v", msgs[0])
	}
	// HEAD's prompt cache key and user tag (F7-09 ruling R28).
	if got["prompt_cache_key"] != "audiobook-filename-parser-v1" || got["user"] != "ao-metadata" {
		t.Errorf("wire body prompt_cache_key %v, user %v", got["prompt_cache_key"], got["user"])
	}
}

// Every synchronous books feature sends the prompt cache key and user tag
// HEAD's internal/ai sent for it (F7-09 ruling R28).
func TestFeatures_SendHEADsPromptCacheKeyAndUser(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, key, user string
		call            func(l *Layer) error
	}{
		{"filename parse", "audiobook-filename-parser-v1", "ao-metadata", func(l *Layer) error {
			_, err := l.ParseFilename(ctx, "Jeph Loeb - Hush.m4b")
			return err
		}},
		{"audiobook parse", "audiobook-context-parser-v1", "ao-metadata", func(l *Layer) error {
			_, err := l.ParseAudiobook(ctx, aitypes.AudiobookContext{FilePath: "/gotham/Hush.m4b"})
			return err
		}},
		{"batch parse", "audiobook-batch-parser-v1", "ao-metadata", func(l *Layer) error {
			_, err := l.ParseBatch(ctx, []string{"Hush.m4b"})
			return err
		}},
		{"cover art", "audiobook-cover-parser-v1", "ao-metadata", func(l *Layer) error {
			_, err := l.ParseCoverArt(ctx, []byte("png"), "image/png")
			return err
		}},
		{"author review", "audiobook-author-dedup-v4", "ao-metadata", func(l *Layer) error {
			_, err := l.ReviewAuthorDuplicates(ctx, []aitypes.AuthorDedupInput{{CanonicalName: "Bruce Wayne"}})
			return err
		}},
		{"author discovery", "audiobook-author-discover-v4", "ao-metadata", func(l *Layer) error {
			_, err := l.DiscoverAuthorDuplicates(ctx, []aitypes.AuthorDiscoveryInput{{ID: 1, Name: "Selina Kyle"}, {ID: 2, Name: "Kyle, Selina"}})
			return err
		}},
		{"metadata rerank", "audiobook-metadata-score-v1", "ao-metadata-review", func(l *Layer) error {
			_, err := l.ScoreMetadataCandidates(ctx, aitypes.MetadataLLMQuery{Title: "Hush"}, []aitypes.MetadataLLMCandidate{{Title: "Hush"}})
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, f := oneText(t, harnessOptions{}, ai.FeatureVision)
			f.ScriptText(reply("{}"))
			_ = tc.call(h.l) // the reply may not decode; the request is what is checked
			c := lastText(t, f)
			if c.Text.PromptCacheKey != tc.key || c.Text.User != tc.user {
				t.Errorf("PromptCacheKey %q, User %q; want %q, %q", c.Text.PromptCacheKey, c.Text.User, tc.key, tc.user)
			}
		})
	}
}
