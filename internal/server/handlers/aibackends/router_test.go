// file: internal/server/handlers/aibackends/router_test.go
// guid: 734b178e-4468-4927-8206-2bf5aae7ecdc

package aibackendshandler_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	aibackendshandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/aibackends"
	"github.com/falkcorp/mediacore/audit"
	"github.com/falkcorp/mediacore/integrations"
	coreai "github.com/falkcorp/mediacore/integrations/ai"
	"github.com/falkcorp/mediacore/integrations/ai/openai"
	"github.com/falkcorp/mediacore/integrations/integrationstest"
	"github.com/falkcorp/mediacore/secrets"
	"github.com/falkcorp/mediacore/storage"
)

// The status routes read a real core router over a real integrations registry
// holding OpenAI-compatible instances, with two capabilities registered.

type memInstances struct{ rows []integrations.StoredInstance }

func (m *memInstances) Load(context.Context) ([]integrations.StoredInstance, error) {
	return m.rows, nil
}
func (*memInstances) Put(context.Context, *storage.Batch, integrations.StoredInstance) (uint64, error) {
	return 0, errors.New("read-only")
}
func (*memInstances) Delete(context.Context, *storage.Batch, integrations.Ref) error {
	return errors.New("read-only")
}

type noSecrets struct{}

func (noSecrets) Get(context.Context, secrets.Name) (secrets.Value, secrets.Meta, error) {
	return secrets.Value{}, secrets.Meta{}, errors.New("none")
}
func (noSecrets) Meta(context.Context, secrets.Name) (secrets.Meta, error) {
	return secrets.Meta{}, errors.New("none")
}
func (noSecrets) Stage(context.Context, *storage.Batch, secrets.Write) error {
	return errors.New("none")
}

type noAudit struct{}

func (noAudit) RecordIn(context.Context, *storage.Batch, audit.Event) error { return nil }

type inst struct {
	name     string
	priority int
	local    bool
	enabled  bool
	set      openai.Settings
}

func settingsMap(t *testing.T, v any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(v)
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(raw, &m))
	return m
}

func newRouter(t *testing.T, insts ...inst) (*coreai.Router, *integrations.Registry) {
	t.Helper()
	store := &memInstances{}
	for _, in := range insts {
		ref := integrations.Ref{Kind: integrations.KindAI, Instance: integrations.InstanceID(in.name)}
		store.rows = append(store.rows, integrations.StoredInstance{Config: integrations.InstanceConfig{
			Ref: ref, Adapter: openai.AdapterID, Name: in.name, Enabled: in.enabled, Priority: in.priority,
			Local: in.local, Origin: integrations.OriginUI, Version: 1, Settings: settingsMap(t, in.set),
		}})
	}
	reg, err := integrations.New(integrations.Options{
		Store: store, NewBatch: func() *storage.Batch { return nil }, Secrets: noSecrets{}, Audit: noAudit{},
		Outbound: (&integrationstest.Outbound{}).Func(),
	})
	require.NoError(t, err)
	d, err := openai.Descriptor()
	require.NoError(t, err)
	require.NoError(t, reg.Register("core", d))
	require.NoError(t, reg.Load(context.Background(), nil))
	t.Cleanup(func() { _ = reg.Close(context.Background()) })
	r, err := coreai.NewRouter(coreai.RouterOptions{Registry: reg})
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close() })
	for _, spec := range []coreai.CapabilitySpec{
		{ID: "books.filename_parse", Kind: coreai.KindText, Description: "parse", DataSent: "names", TypicalRequest: "1"},
		{ID: "books.embed_text", Kind: coreai.KindEmbed, Description: "embed", DataSent: "titles", TypicalRequest: "64"},
	} {
		_, err := r.RegisterCapability("books", spec)
		require.NoError(t, err)
	}
	r.FreezeCatalog()
	return r, reg
}

func serve(t *testing.T, h gin.HandlerFunc) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	e := gin.New()
	e.GET("/x", h)
	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodGet, "/x", nil)
	e.ServeHTTP(w, req)
	return w
}

func decode[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	var body struct {
		Data T `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body), w.Body.String())
	return body.Data
}

// Without a router the three status routes answer 503 instead of reading
// process state that no longer exists.
func TestStatusRoutes_UnavailableWithoutRouter(t *testing.T) {
	h := aibackendshandler.New(nil, nil)
	for name, fn := range map[string]gin.HandlerFunc{
		"capabilities": h.Capabilities, "endpoints": h.EndpointsStatus, "backends": h.Status,
	} {
		require.Equal(t, http.StatusServiceUnavailable, serve(t, fn).Code, name)
	}
}

// /ai/capabilities serves the router's catalog, sorted by ID, with its
// disclosure texts.
func TestCapabilities_ServesTheRouterCatalog(t *testing.T) {
	r, reg := newRouter(t)
	h := aibackendshandler.New(nil, nil, aibackendshandler.WithAI(r, reg))
	w := serve(t, h.Capabilities)
	require.Equal(t, http.StatusOK, w.Code)
	got := decode[struct {
		Capabilities []aibackendshandler.CapabilityInfo `json:"capabilities"`
	}](t, w).Capabilities
	require.Len(t, got, 2)
	require.Equal(t, "books.embed_text", got[0].ID)
	require.Equal(t, "embed", got[0].Kind)
	require.Equal(t, "titles", got[0].DataSent)
	require.Equal(t, []string{}, got[0].RequiredFeatures)
	require.Equal(t, "books.filename_parse", got[1].ID)
}

// /ai/endpoints/status lists every ai instance with the router's state and
// the per-capability coverage, and never echoes a secret setting.
func TestEndpointsStatus_InstancesCoverageAndBench(t *testing.T) {
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(failing.Close)
	text := openai.Settings{URL: failing.URL + "/v1", APIKey: secrets.RefTo("openai_api_key")}
	text.Concurrency, text.TextModel, text.Locality = 2, "chat-m", coreai.LocalityLocal
	text.Capabilities = []string{"books.filename_parse"}
	embed := openai.Settings{URL: "http://192.0.2.11:11434/v1"}
	embed.Concurrency, embed.EmbedModel, embed.Locality = 1, "embed-m", coreai.LocalityLocal
	embed.Capabilities = []string{"books.embed_text"}
	r, reg := newRouter(t,
		inst{name: "chat", priority: 1, local: true, enabled: true, set: text},
		inst{name: "emb", priority: 2, local: true, enabled: true, set: embed})

	// A failed call benches the chat endpoint.
	parse, _, ok := r.Lookup("books.filename_parse")
	require.True(t, ok)
	_, err := r.Generate(context.Background(), parse, coreai.TextRequest{Messages: []coreai.Message{{Role: coreai.RoleUser, Parts: []coreai.Part{{Text: "x"}}}}})
	require.Error(t, err)
	until, benched := r.BenchedUntil(integrations.Ref{Kind: integrations.KindAI, Instance: "chat"})
	require.True(t, benched)
	require.True(t, until.After(time.Now()))

	h := aibackendshandler.New(nil, nil, aibackendshandler.WithAI(r, reg))
	w := serve(t, h.EndpointsStatus)
	require.Equal(t, http.StatusOK, w.Code)
	require.NotContains(t, w.Body.String(), "api_key")
	got := decode[aibackendshandler.EndpointsStatusResponse](t, w)

	require.Len(t, got.Endpoints, 2)
	byRef := map[string]aibackendshandler.EndpointStatus{}
	for _, e := range got.Endpoints {
		byRef[e.Ref] = e
	}
	chat := byRef["ai/chat"]
	require.True(t, chat.InCooldown)
	require.NotNil(t, chat.CooldownUntil)
	require.Equal(t, "chat-m", chat.Settings["text_model"])
	emb := byRef["ai/emb"]
	require.False(t, emb.InCooldown)
	require.Equal(t, 1, emb.Concurrency)

	require.Len(t, got.Coverage, 2)
	require.Equal(t, "books.embed_text", got.Coverage[0].Capability)
	require.Equal(t, []string{"ai/emb"}, got.Coverage[0].Candidates)
	require.Equal(t, "books.filename_parse", got.Coverage[1].Capability)
	require.Empty(t, got.Coverage[1].Candidates, "a benched endpoint is no candidate")
	require.NotEmpty(t, got.Coverage[1].Refusals)
}

// /ai/backends/status probes each enabled local OpenAI-compatible instance's
// Ollama tag list and reports its models' pulled state; remote and disabled
// instances are not probed.
func TestBackendsStatus_ProbesLocalInstances(t *testing.T) {
	var probes int
	ollama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		probes++
		require.Equal(t, "/api/tags", r.URL.Path)
		_, _ = w.Write([]byte(`{"models":[{"name":"bge-m3:latest"}]}`))
	}))
	t.Cleanup(ollama.Close)
	local := openai.Settings{URL: ollama.URL + "/v1"}
	local.Concurrency, local.TextModel, local.EmbedModel = 1, "llama3", "bge-m3"
	remote := openai.Settings{URL: "https://api.example.invalid/v1"}
	remote.Concurrency, remote.TextModel = 1, "gpt"
	r, reg := newRouter(t,
		inst{name: "box", priority: 1, local: true, enabled: true, set: local},
		inst{name: "off", priority: 2, local: true, enabled: false, set: local},
		inst{name: "cloud", priority: 3, enabled: true, set: remote})

	h := aibackendshandler.New(nil, nil, aibackendshandler.WithAI(r, reg))
	w := serve(t, h.Status)
	require.Equal(t, http.StatusOK, w.Code)
	got := decode[aibackendshandler.StatusResponse](t, w)
	require.Equal(t, 1, probes)
	require.Len(t, got.Backends, 1)
	b := got.Backends[0]
	require.Equal(t, "ai/box", b.Ref)
	require.True(t, b.Reachable)
	require.Equal(t, &aibackendshandler.ModelStatus{Name: "bge-m3", Pulled: true}, b.EmbeddingModel)
	require.Equal(t, &aibackendshandler.ModelStatus{Name: "llama3", Pulled: false}, b.LLMModel)
}

// An unreachable local instance is reported, not an error.
func TestBackendsStatus_UnreachableIsReported(t *testing.T) {
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	local := openai.Settings{URL: dead.URL + "/v1"}
	local.Concurrency, local.EmbedModel = 1, "bge-m3"
	r, reg := newRouter(t, inst{name: "box", priority: 1, local: true, enabled: true, set: local})
	h := aibackendshandler.New(nil, nil, aibackendshandler.WithAI(r, reg))
	got := decode[aibackendshandler.StatusResponse](t, serve(t, h.Status))
	require.Len(t, got.Backends, 1)
	require.False(t, got.Backends[0].Reachable)
	require.Contains(t, got.Backends[0].Error, "unreachable")
	require.False(t, got.Backends[0].EmbeddingModel.Pulled)
}
