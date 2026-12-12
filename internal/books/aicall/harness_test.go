// file: internal/books/aicall/harness_test.go
// guid: 15875b87-6522-46a4-8c48-a61559a3086a

package aicall

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/cockroachdb/pebble/v2/vfs"

	"github.com/falkcorp/mediacore/audit"
	"github.com/falkcorp/mediacore/config"
	"github.com/falkcorp/mediacore/coretest"
	"github.com/falkcorp/mediacore/integrations"
	"github.com/falkcorp/mediacore/integrations/ai"
	"github.com/falkcorp/mediacore/integrations/ai/openai"
	"github.com/falkcorp/mediacore/integrations/integrationstest"
	"github.com/falkcorp/mediacore/secrets"
	"github.com/falkcorp/mediacore/storage"
)

// The harness is a real core ai.Router over a real integrations.Registry, with
// books' 13 capabilities registered through Register and the catalog frozen, as
// the kernel will hold it after the flip. Its endpoints are served either by
// coretest.FakeAI (the scriptable backend core ships for module tests, behind
// ai.Adapter) or by core's real OpenAI-compatible adapter talking to an
// httptest server. The job store is the native one over an in-memory pebble,
// so SubmitBatch writes real job rows.

// fakeAdapter is the adapter ID of the FakeAI endpoints.
const fakeAdapter integrations.AdapterID = "books.fake_ai"

// fakeSettings is the FakeAI adapter's settings: the routing fields only.
type fakeSettings struct {
	ai.EndpointSettings
}

// memInstances is an instance store that holds the rows a test loads.
type memInstances struct{ rows []integrations.StoredInstance }

func (m *memInstances) Load(context.Context) ([]integrations.StoredInstance, error) {
	return m.rows, nil
}
func (*memInstances) Put(context.Context, *storage.Batch, integrations.StoredInstance) (uint64, error) {
	return 0, errors.New("the harness loads instances, it does not put them")
}
func (*memInstances) Delete(context.Context, *storage.Batch, integrations.Ref) error {
	return errors.New("the harness loads instances, it does not delete them")
}

type noSecrets struct{}

func (noSecrets) Get(context.Context, secrets.Name) (secrets.Value, secrets.Meta, error) {
	return secrets.Value{}, secrets.Meta{}, errors.New("no secrets in the harness")
}
func (noSecrets) Meta(context.Context, secrets.Name) (secrets.Meta, error) {
	return secrets.Meta{}, errors.New("no secrets in the harness")
}
func (noSecrets) Stage(context.Context, *storage.Batch, secrets.Write) error {
	return errors.New("no secrets in the harness")
}

type noAudit struct{}

func (noAudit) RecordIn(context.Context, *storage.Batch, audit.Event) error { return nil }

// endpoint is one ai instance the harness loads.
type endpoint struct {
	name     string
	priority int
	set      ai.EndpointSettings
	fake     *coretest.FakeAI // served by the FakeAI adapter, or
	url      string           // by core's OpenAI-compatible adapter at this /v1 root
}

// harness is the router, books' handles over it, and the job store.
type harness struct {
	r    *ai.Router
	caps Caps
	l    *Layer
	jobs ai.JobStore
}

// harnessOptions tunes newHarness.
type harnessOptions struct {
	noBatchTasks bool // leave the batch apply tasks unbuilt, so SubmitBatch refuses
	batchDeps    BatchDeps
	layer        Options
}

// textEndpoint ticks every books text capability with model.
func textEndpoint(model string, features ...ai.Feature) ai.EndpointSettings {
	return ai.EndpointSettings{Concurrency: 2, TextModel: model, Features: features, Locality: ai.LocalityLocal,
		Capabilities: []string{
			"books.filename_parse", "books.audiobook_parse", "books.cover_art_vision", "books.author_review",
			"books.author_discovery", "books.metadata_rerank", "books.dedup_review", "books.author_dedup_batch",
		}}
}

// embedEndpoint ticks books.embed_text with model.
func embedEndpoint(model string) ai.EndpointSettings {
	return ai.EndpointSettings{Concurrency: 1, EmbedModel: model, Locality: ai.LocalityLocal,
		Capabilities: []string{"books.embed_text"}}
}

func settingsMap(t testing.TB, v any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// passHTTP is an Outbound that sends every request straight to the network
// (an httptest server here): the gate is not what these tests are about.
type passHTTP struct {
	c *http.Client
	g integrations.Gate
}

func (p passHTTP) Do(req *http.Request) (*http.Response, error) { return p.c.Do(req) }
func (p passHTTP) Client() *http.Client                         { return p.c }
func (p passHTTP) Gate() integrations.Gate                      { return p.g }

func newHarness(t testing.TB, o harnessOptions, eps ...endpoint) *harness {
	t.Helper()
	ctx := context.Background()
	opened, err := storage.Open(ctx, storage.OpenOptions{
		Path:            filepath.Join(t.TempDir(), "main.pebble"),
		Owners:          []storage.OwnerSpec{{Owner: ai.Owner, Spec: ai.StorageSpec(), Enabled: true}},
		Build:           "aicall+test",
		FreeSpaceMargin: 1,
		FS:              storage.FSOf(vfs.NewMem()),
	})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	db, err := opened.Prepare(ctx)
	if err == nil {
		err = db.Migrate(ctx)
	}
	if err != nil {
		_ = opened.Close()
		t.Fatalf("boot store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ks, ok := db.Keyspace(ai.Owner)
	if !ok {
		t.Fatal("no ai keyspace")
	}

	fakes := map[integrations.InstanceID]*coretest.FakeAI{}
	store := &memInstances{}
	for _, ep := range eps {
		ref := integrations.Ref{Kind: integrations.KindAI, Instance: integrations.InstanceID(ep.name)}
		cfg := integrations.InstanceConfig{Ref: ref, Name: ep.name, Enabled: true, Priority: ep.priority,
			Origin: integrations.OriginUI, Version: 1}
		if ep.fake != nil {
			fakes[ref.Instance] = ep.fake
			cfg.Adapter = fakeAdapter
			cfg.Settings = settingsMap(t, fakeSettings{ep.set})
		} else {
			cfg.Adapter = openai.AdapterID
			cfg.Settings = settingsMap(t, openai.Settings{EndpointSettings: ep.set, URL: ep.url})
		}
		store.rows = append(store.rows, integrations.StoredInstance{Config: cfg})
	}
	outbound := func(s integrations.OutboundSpec) (integrations.HTTP, integrations.Gate) {
		fakeHTTP, admitAll := (&integrationstest.Outbound{}).Func()(s)
		if s.Adapter == openai.AdapterID {
			return passHTTP{c: &http.Client{Transport: http.DefaultTransport}, g: admitAll}, admitAll
		}
		return fakeHTTP, admitAll
	}
	reg, err := integrations.New(integrations.Options{
		Store: store, NewBatch: func() *storage.Batch { return nil }, Secrets: noSecrets{}, Audit: noAudit{},
		Outbound: outbound,
	})
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	schema, err := config.SchemaFor[fakeSettings]()
	if err != nil {
		t.Fatal(err)
	}
	build := func(_ context.Context, _ integrations.Env, cfg integrations.InstanceConfig) (ai.Backend, error) {
		f, ok := fakes[cfg.Ref.Instance]
		if !ok {
			return nil, fmt.Errorf("no fake for %s", cfg.Ref)
		}
		return f, nil
	}
	if err := reg.Register("books", ai.Adapter(integrations.Meta{ID: fakeAdapter, DisplayName: "Fake AI", Version: "1.0.0", Settings: schema}, build)); err != nil {
		t.Fatalf("register fake adapter: %v", err)
	}
	d, err := openai.Descriptor()
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.Register("core", d); err != nil {
		t.Fatalf("register openai adapter: %v", err)
	}
	if err := reg.Load(ctx, nil); err != nil {
		t.Fatalf("load: %v", err)
	}
	t.Cleanup(func() { _ = reg.Close(context.Background()) })

	jobs := ai.NativeJobStore(ks)
	r, err := ai.NewRouter(ai.RouterOptions{Registry: reg, Jobs: jobs, NewBatch: ks.NewIndexedBatch})
	if err != nil {
		t.Fatalf("router: %v", err)
	}
	t.Cleanup(func() { _ = r.Close() })
	caps, err := Register(r)
	if err != nil {
		t.Fatal(err)
	}
	if !o.noBatchTasks {
		_ = BatchTasks(caps, o.batchDeps)
	}
	r.FreezeCatalog()
	return &harness{r: r, caps: caps, l: New(r, caps, o.layer), jobs: jobs}
}
