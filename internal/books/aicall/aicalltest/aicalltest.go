// file: internal/books/aicall/aicalltest/aicalltest.go
// guid: 8148b7df-6aaf-4386-bd6d-b1b2f85d55cf

// Package aicalltest builds books' AI layer over a real core router for tests
// outside internal/books/aicall: an integrations registry holding
// OpenAI-compatible instances (core's real adapter, pointed at a test server),
// books' 13 capabilities registered, the catalog frozen, and a native job store
// over an in-memory pebble. It is the server tests' stand-in for the kernel's
// Deps.AI after the F7-09 flip.
package aicalltest

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/cockroachdb/pebble/v2/vfs"

	"github.com/falkcorp/audiobook-organizer/internal/books/aicall"
	"github.com/falkcorp/mediacore/audit"
	"github.com/falkcorp/mediacore/integrations"
	"github.com/falkcorp/mediacore/integrations/ai"
	"github.com/falkcorp/mediacore/integrations/ai/openai"
	"github.com/falkcorp/mediacore/integrations/integrationstest"
	"github.com/falkcorp/mediacore/secrets"
	"github.com/falkcorp/mediacore/storage"
)

// Endpoint is one OpenAI-compatible ai instance: its name (the instance ID),
// its priority, its routing settings, and the /v1 root it talks to.
type Endpoint struct {
	Name     string
	Priority int
	Settings ai.EndpointSettings
	URL      string
}

// TextEndpoint ticks every books text capability with model, local.
func TextEndpoint(name, url, model string) Endpoint {
	return Endpoint{Name: name, Priority: 1, URL: url, Settings: ai.EndpointSettings{
		Concurrency: 2, TextModel: model, Locality: ai.LocalityLocal,
		Capabilities: []string{
			"books.filename_parse", "books.audiobook_parse", "books.author_review",
			"books.author_discovery", "books.metadata_rerank",
		}}}
}

// Harness is the router, its registry, books' handles and the layer.
type Harness struct {
	Router   *ai.Router
	Registry *integrations.Registry
	Caps     aicall.Caps
	Layer    *aicall.Layer
}

// New builds the harness; everything it opens is closed at t's cleanup.
// opts is the layer's options.
func New(t testing.TB, opts aicall.Options, eps ...Endpoint) *Harness {
	t.Helper()
	ctx := context.Background()
	opened, err := storage.Open(ctx, storage.OpenOptions{
		Path:            filepath.Join(t.TempDir(), "main.pebble"),
		Owners:          []storage.OwnerSpec{{Owner: ai.Owner, Spec: ai.StorageSpec(), Enabled: true}},
		Build:           "aicalltest",
		FreeSpaceMargin: 1,
		FS:              storage.FSOf(vfs.NewMem()),
	})
	if err != nil {
		t.Fatalf("aicalltest: open store: %v", err)
	}
	db, err := opened.Prepare(ctx)
	if err == nil {
		err = db.Migrate(ctx)
	}
	if err != nil {
		_ = opened.Close()
		t.Fatalf("aicalltest: boot store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ks, ok := db.Keyspace(ai.Owner)
	if !ok {
		t.Fatal("aicalltest: no ai keyspace")
	}

	store := &instances{}
	for _, ep := range eps {
		ref := integrations.Ref{Kind: integrations.KindAI, Instance: integrations.InstanceID(ep.Name)}
		raw, err := json.Marshal(openai.Settings{EndpointSettings: ep.Settings, URL: ep.URL})
		if err != nil {
			t.Fatal(err)
		}
		var settings map[string]any
		if err := json.Unmarshal(raw, &settings); err != nil {
			t.Fatal(err)
		}
		store.rows = append(store.rows, integrations.StoredInstance{Config: integrations.InstanceConfig{
			Ref: ref, Adapter: openai.AdapterID, Name: ep.Name, Enabled: true, Priority: ep.Priority,
			Local: true, Origin: integrations.OriginUI, Version: 1, Settings: settings,
		}})
	}
	outbound := func(s integrations.OutboundSpec) (integrations.HTTP, integrations.Gate) {
		_, admitAll := (&integrationstest.Outbound{}).Func()(s)
		return direct{c: &http.Client{Transport: http.DefaultTransport}, g: admitAll}, admitAll
	}
	reg, err := integrations.New(integrations.Options{
		Store: store, NewBatch: func() *storage.Batch { return nil }, Secrets: noSecrets{}, Audit: noAudit{},
		Outbound: outbound,
	})
	if err != nil {
		t.Fatalf("aicalltest: registry: %v", err)
	}
	d, err := openai.Descriptor()
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.Register("core", d); err != nil {
		t.Fatalf("aicalltest: register adapter: %v", err)
	}
	if err := reg.Load(ctx, nil); err != nil {
		t.Fatalf("aicalltest: load: %v", err)
	}
	t.Cleanup(func() { _ = reg.Close(context.Background()) })

	r, err := ai.NewRouter(ai.RouterOptions{Registry: reg, Jobs: ai.NativeJobStore(ks), NewBatch: ks.NewIndexedBatch})
	if err != nil {
		t.Fatalf("aicalltest: router: %v", err)
	}
	t.Cleanup(func() { _ = r.Close() })
	caps, err := aicall.Register(r)
	if err != nil {
		t.Fatal(err)
	}
	r.FreezeCatalog()
	return &Harness{Router: r, Registry: reg, Caps: caps, Layer: aicall.New(r, caps, opts)}
}

// instances is an instance store holding the rows New loads.
type instances struct{ rows []integrations.StoredInstance }

func (m *instances) Load(context.Context) ([]integrations.StoredInstance, error) { return m.rows, nil }
func (*instances) Put(context.Context, *storage.Batch, integrations.StoredInstance) (uint64, error) {
	return 0, errors.New("aicalltest: read-only instances")
}
func (*instances) Delete(context.Context, *storage.Batch, integrations.Ref) error {
	return errors.New("aicalltest: read-only instances")
}

type noSecrets struct{}

func (noSecrets) Get(context.Context, secrets.Name) (secrets.Value, secrets.Meta, error) {
	return secrets.Value{}, secrets.Meta{}, errors.New("aicalltest: no secrets")
}
func (noSecrets) Meta(context.Context, secrets.Name) (secrets.Meta, error) {
	return secrets.Meta{}, errors.New("aicalltest: no secrets")
}
func (noSecrets) Stage(context.Context, *storage.Batch, secrets.Write) error {
	return errors.New("aicalltest: no secrets")
}

type noAudit struct{}

func (noAudit) RecordIn(context.Context, *storage.Batch, audit.Event) error { return nil }

// direct sends every request straight to the network (a test server): the
// egress gate is not what the callers test.
type direct struct {
	c *http.Client
	g integrations.Gate
}

func (p direct) Do(req *http.Request) (*http.Response, error) { return p.c.Do(req) }
func (p direct) Client() *http.Client                         { return p.c }
func (p direct) Gate() integrations.Gate                      { return p.g }
