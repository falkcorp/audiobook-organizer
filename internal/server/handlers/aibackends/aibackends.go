// file: internal/server/handlers/aibackends/aibackends.go
// guid: 7c3d9e21-4a5b-4f6c-9d8e-1a2b3c4d5e6f

// Package aibackendshandler serves the AI status routes HEAD kept (F7-09 R8),
// re-backed on core's AI router and the integrations registry: the capability
// catalog, each ai instance's live routing state and coverage, a pulled-model
// probe of the local OpenAI-compatible instances, and a pull-model endpoint
// that shells out to the managed Ollama binary (internal/tools.ToolRegistry,
// the lifecycle behind /api/v1/tools).
package aibackendshandler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/falkcorp/audiobook-organizer/internal/httputil"
	"github.com/falkcorp/audiobook-organizer/internal/tools"
	"github.com/falkcorp/mediacore/integrations"
	coreai "github.com/falkcorp/mediacore/integrations/ai"
)

// pullTimeout bounds a single `ollama pull` invocation. Model pulls can be
// several GB; 30 minutes is generous enough for a slow connection while still
// giving up rather than hanging the handler goroutine forever.
const pullTimeout = 30 * time.Minute

// statusProbeTimeout bounds the GET /api/tags probe used to determine
// reachability and list pulled models. Kept short so Settings page loads
// don't stall waiting on a down local endpoint.
const statusProbeTimeout = 3 * time.Second

// Handler provides HTTP handlers for /api/v1/ai/backends, /ai/capabilities and
// /ai/endpoints/status.
type Handler struct {
	registry *tools.ToolRegistry
	// daemon returns the managed Ollama daemon, nil when there is none; the
	// server resolves it at its start, after the routes are wired.
	daemon func() *tools.OllamaDaemon
	// router and instances are core's AI router and the integrations
	// registry (WithAI). Without them the three status routes answer 503.
	router    *coreai.Router
	instances *integrations.Registry
	// probeClient sends the /api/tags probe; http.DefaultClient unless a test
	// sets it.
	probeClient *http.Client
}

// Option configures a Handler.
type Option func(*Handler)

// WithAI backs the status routes on core's router and the integrations
// registry. A nil router or registry leaves them unavailable (503).
func WithAI(r *coreai.Router, reg *integrations.Registry) Option {
	return func(h *Handler) {
		h.router, h.instances = r, reg
	}
}

// New constructs a Handler. registry may be nil in tests that only exercise
// the status routes (pull-model requires a non-nil registry to resolve the
// ollama binary). daemon, read per request, may be nil or return nil (e.g.
// Ollama tool mode disabled, or the binary not found); PullModel then falls back to invoking the CLI directly without ensuring a
// managed daemon is running.
func New(registry *tools.ToolRegistry, daemon func() *tools.OllamaDaemon, opts ...Option) *Handler {
	if daemon == nil {
		daemon = func() *tools.OllamaDaemon { return nil }
	}
	h := &Handler{registry: registry, daemon: daemon, probeClient: http.DefaultClient}
	for _, o := range opts {
		if o != nil {
			o(h)
		}
	}
	return h
}

// available answers 503 and reports false when the handler has no router.
func (h *Handler) available(c *gin.Context) bool {
	if h.router == nil || h.instances == nil {
		httputil.RespondWithServiceUnavailable(c, "AI routing is not configured")
		return false
	}
	return true
}

// ModelStatus reports whether a single named model has been pulled into the
// probed local endpoint.
type ModelStatus struct {
	Name   string `json:"name"`
	Pulled bool   `json:"pulled"`
}

// BackendStatus is one probed local OpenAI-compatible instance.
type BackendStatus struct {
	Ref            string       `json:"ref"`
	Name           string       `json:"name"`
	URL            string       `json:"url"`
	Reachable      bool         `json:"reachable"`
	Error          string       `json:"error,omitempty"`
	EmbeddingModel *ModelStatus `json:"embedding_model,omitempty"`
	LLMModel       *ModelStatus `json:"llm_model,omitempty"`
}

// StatusResponse is the response body for GET /api/v1/ai/backends/status.
// HEAD reported one local backend picked by the ai_backend modes; the flip
// folded those modes into the ai instances (M6), so the route reports every
// enabled local OpenAI-compatible instance.
type StatusResponse struct {
	Backends []BackendStatus `json:"backends"`
}

// Status probes every enabled local OpenAI-compatible ai instance and reports
// whether its configured text and embedding models are pulled, so the
// Settings UI can decide whether to prompt for a model pull.
//
//	GET /api/v1/ai/backends/status
func (h *Handler) Status(c *gin.Context) {
	if !h.available(c) {
		return
	}
	resp := StatusResponse{Backends: []BackendStatus{}}
	for inst := range h.instances.Instances(integrations.KindAI) {
		if !inst.Enabled || !inst.Local || inst.Adapter != openAICompatAdapter {
			continue
		}
		base := settingString(inst.Settings, "url")
		if base == "" {
			continue
		}
		b := BackendStatus{Ref: inst.Ref.String(), Name: inst.Name, URL: base}
		ctx, cancel := context.WithTimeout(c.Request.Context(), statusProbeTimeout)
		pulled, err := listPulledModels(ctx, h.probeClient, base)
		cancel()
		b.Reachable = err == nil
		if err != nil {
			b.Error = "local endpoint unreachable: " + err.Error()
		}
		if m := settingString(inst.Settings, "embed_model"); m != "" {
			b.EmbeddingModel = &ModelStatus{Name: m, Pulled: modelPresent(pulled, m)}
		}
		if m := settingString(inst.Settings, "text_model"); m != "" {
			b.LLMModel = &ModelStatus{Name: m, Pulled: modelPresent(pulled, m)}
		}
		resp.Backends = append(resp.Backends, b)
	}
	httputil.RespondWithOK(c, resp)
}

// openAICompatAdapter is core's OpenAI-compatible adapter, the one whose local
// instances speak Ollama's API.
const openAICompatAdapter integrations.AdapterID = "core.openai_compat"

func settingString(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}

// pullModelRequest is the request body for POST /api/v1/ai/backends/pull-model.
type pullModelRequest struct {
	Model string `json:"model" binding:"required"`
}

// modelNameRe matches valid Ollama model references (name[:tag], optional
// registry/namespace path segments). Anything else — in particular values
// starting with "-", which the ollama CLI would parse as flags (argv
// injection) — is rejected before reaching exec.
var modelNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*(?:/[a-zA-Z0-9][a-zA-Z0-9._-]*)*(?::[a-zA-Z0-9][a-zA-Z0-9._-]*)?$`)

// PullModel shells out to the managed `ollama` binary (resolved through
// ToolRegistry, the same lifecycle backing /api/v1/tools/:name/install) to
// pull req.Model. It runs synchronously and returns once the pull completes
// or pullTimeout elapses — there is no op-registry/streaming progress channel
// for this endpoint; the frontend re-polls Status after this call returns,
// mirroring the existing ToolsPanel install-then-refetch pattern.
//
//	POST /api/v1/ai/backends/pull-model
func (h *Handler) PullModel(c *gin.Context) {
	var req pullModelRequest
	if err := c.ShouldBindJSON(&req); err != nil || req.Model == "" {
		httputil.RespondWithBadRequest(c, "model is required")
		return
	}
	if !modelNameRe.MatchString(req.Model) {
		httputil.RespondWithBadRequest(c, "invalid model name")
		return
	}

	if h.registry == nil {
		httputil.RespondWithServiceUnavailable(c, "tool registry not configured")
		return
	}

	binPath, err := h.registry.Resolve("ollama")
	if err != nil {
		httputil.RespondWithServiceUnavailable(c, "ollama is not available: "+err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), pullTimeout)
	defer cancel()

	// The ollama CLI's "pull" subcommand talks to a running "ollama serve"
	// daemon over the local API, so ensure the managed daemon is up first
	// (same pre-flight as drainEmbedQueue). Stop it back down once the pull
	// finishes so an on-demand pull doesn't leave the daemon resident.
	if d := h.daemon(); d != nil {
		if err := d.EnsureRunningOrAdopt(ctx); err != nil {
			httputil.RespondWithServiceUnavailable(c, "failed to start ollama: "+err.Error())
			return
		}
		defer d.StopWhenIdle(ctx) //nolint:errcheck
	}

	cmd := exec.CommandContext(ctx, binPath, "pull", req.Model)
	out, err := cmd.CombinedOutput()
	if err != nil {
		httputil.RespondWithInternalError(c, "ollama pull failed: "+err.Error()+": "+string(out))
		return
	}

	httputil.RespondWithOK(c, gin.H{
		"model":  req.Model,
		"pulled": true,
	})
}

// CapabilityInfo is one catalog entry as served by GET /api/v1/ai/capabilities.
type CapabilityInfo struct {
	ID               string   `json:"id"`
	Kind             string   `json:"kind"`
	RequiredFeatures []string `json:"required_features"`
	OptionalFeatures []string `json:"optional_features"`
	Description      string   `json:"description"`
	DataSent         string   `json:"data_sent"`
	TypicalRequest   string   `json:"typical_request"`
}

// Capabilities serves the router's capability catalog (the checkbox list),
// including what each capability sends off the machine, so an operator can
// decide which servers to trust with it.
//
//	GET /api/v1/ai/capabilities
func (h *Handler) Capabilities(c *gin.Context) {
	if !h.available(c) {
		return
	}
	out := []CapabilityInfo{}
	for s := range h.router.Catalog() {
		out = append(out, CapabilityInfo{
			ID:               s.ID,
			Kind:             string(s.Kind),
			RequiredFeatures: featureStrings(s.RequiredFeatures),
			OptionalFeatures: featureStrings(s.OptionalFeatures),
			Description:      s.Description,
			DataSent:         s.DataSent,
			TypicalRequest:   s.TypicalRequest,
		})
	}
	slices.SortFunc(out, func(a, b CapabilityInfo) int { return strings.Compare(a.ID, b.ID) })
	httputil.RespondWithOK(c, gin.H{"capabilities": out})
}

func featureStrings[F ~string](fs []F) []string {
	out := make([]string, 0, len(fs))
	for _, f := range fs {
		out = append(out, string(f))
	}
	return out
}

// statusSettingKeys are the instance settings EndpointsStatus echoes. Secret
// fields (api_key) are never among them.
var statusSettingKeys = []string{
	"url", "concurrency", "capabilities", "text_model", "embed_model", "transcribe_model",
	"capability_models", "labels", "features", "require_gpu", "locality",
}

// EndpointStatus is one ai instance plus the router's live state for it.
type EndpointStatus struct {
	Ref      string         `json:"ref"`
	Name     string         `json:"name"`
	Adapter  string         `json:"adapter"`
	Enabled  bool           `json:"enabled"`
	Priority int            `json:"priority"`
	Local    bool           `json:"local"`
	Settings map[string]any `json:"settings"`
	// InFlight and Concurrency are the router's slot state for the instance,
	// read from the first capability that selects it (0 when none does).
	InFlight      int        `json:"in_flight"`
	Concurrency   int        `json:"concurrency"`
	InCooldown    bool       `json:"in_cooldown"`
	CooldownUntil *time.Time `json:"cooldown_until,omitempty"`
}

// Refusal is why selection left one instance out for a capability.
type Refusal struct {
	Endpoint string `json:"endpoint"`
	Reason   string `json:"reason"`
}

// CapabilityCoverage is what the router would pick for one capability: the
// candidates in order, and why every other instance was refused.
type CapabilityCoverage struct {
	Capability string    `json:"capability"`
	Candidates []string  `json:"candidates"`
	Refusals   []Refusal `json:"refusals"`
}

// EndpointsStatusResponse is the body of GET /api/v1/ai/endpoints/status.
type EndpointsStatusResponse struct {
	Endpoints []EndpointStatus     `json:"endpoints"`
	Coverage  []CapabilityCoverage `json:"coverage"`
}

// EndpointsStatus reports each ai instance with the router's in-flight and
// cooldown state, plus per-capability coverage. It never contacts an endpoint.
//
//	GET /api/v1/ai/endpoints/status
func (h *Handler) EndpointsStatus(c *gin.Context) {
	if !h.available(c) {
		return
	}
	type slot struct{ inFlight, concurrency int }
	slots := map[integrations.Ref]slot{}
	coverage := []CapabilityCoverage{}
	for s := range h.router.Catalog() {
		capb, _, ok := h.router.Lookup(s.ID)
		if !ok {
			continue
		}
		cands, refusals, err := h.router.Candidates(capb)
		if err != nil {
			continue
		}
		cc := CapabilityCoverage{Capability: s.ID, Candidates: []string{}, Refusals: []Refusal{}}
		for _, ep := range cands {
			cc.Candidates = append(cc.Candidates, ep.Ref.String())
			if _, seen := slots[ep.Ref]; !seen {
				slots[ep.Ref] = slot{ep.InFlight, ep.Concurrency}
			}
		}
		for _, r := range refusals {
			cc.Refusals = append(cc.Refusals, Refusal{Endpoint: r.Endpoint.String(), Reason: r.Reason})
		}
		coverage = append(coverage, cc)
	}
	slices.SortFunc(coverage, func(a, b CapabilityCoverage) int { return strings.Compare(a.Capability, b.Capability) })

	eps := []EndpointStatus{}
	for inst := range h.instances.Instances(integrations.KindAI) {
		st := EndpointStatus{
			Ref: inst.Ref.String(), Name: inst.Name, Adapter: string(inst.Adapter),
			Enabled: inst.Enabled, Priority: inst.Priority, Local: inst.Local,
			Settings: map[string]any{},
		}
		for _, k := range statusSettingKeys {
			if v, ok := inst.Settings[k]; ok {
				st.Settings[k] = v
			}
		}
		if sl, ok := slots[inst.Ref]; ok {
			st.InFlight, st.Concurrency = sl.inFlight, sl.concurrency
		}
		if until, benched := h.router.BenchedUntil(inst.Ref); benched {
			st.InCooldown, st.CooldownUntil = true, &until
		}
		eps = append(eps, st)
	}
	httputil.RespondWithOK(c, EndpointsStatusResponse{Endpoints: eps, Coverage: coverage})
}

// ollamaTagsResponse mirrors the subset of Ollama's native GET /api/tags
// response body this package needs.
type ollamaTagsResponse struct {
	Models []struct {
		Name string `json:"name"`
	} `json:"models"`
}

// listPulledModels fetches GET {baseURL}/api/tags (stripping a trailing "/v1"
// since Ollama's native tags endpoint is unversioned, matching
// HEAD's Ollama probe) and returns the pulled model names.
func listPulledModels(ctx context.Context, client *http.Client, baseURL string) ([]string, error) {
	root := strings.TrimSuffix(strings.TrimRight(baseURL, "/"), "/v1")
	url := strings.TrimRight(root, "/") + "/api/tags"

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close() //nolint:errcheck
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("unexpected status %d from %s", resp.StatusCode, url)
	}

	var tags ollamaTagsResponse
	if err := json.NewDecoder(resp.Body).Decode(&tags); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(tags.Models))
	for _, m := range tags.Models {
		names = append(names, m.Name)
	}
	return names, nil
}

// modelPresent reports whether want matches any pulled model name. Ollama tag
// names commonly include a ":tag" suffix (e.g. "bge-m3:latest"); a bare model
// name configured without a tag should still match the tagged entry, so this
// compares both the exact name and the name with its tag suffix stripped.
func modelPresent(pulled []string, want string) bool {
	for _, name := range pulled {
		if name == want {
			return true
		}
		if base, _, ok := strings.Cut(name, ":"); ok && base == want {
			return true
		}
	}
	return false
}
