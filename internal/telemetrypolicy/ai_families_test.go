// file: internal/telemetrypolicy/ai_families_test.go
// guid: a062bdd2-e1b0-4bff-9a2b-c18067e63916

package telemetrypolicy

// Core's AI router families (<namespace>_ai_*) on the served registry, and the
// guard that HEAD's ai.* and ai_dispatch.* families stay gone (F7-09 flip
// stage 4a). Core contracts its own families in
// core/integrations/ai/testdata/series.golden; this package seeds them only so
// the dashboard and rule references (deploy_reference_test.go) resolve against
// a real scrape, and reads that golden for the AI dashboard check.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/falkcorp/mediacore/audit"
	"github.com/falkcorp/mediacore/config"
	"github.com/falkcorp/mediacore/coretest"
	"github.com/falkcorp/mediacore/integrations"
	"github.com/falkcorp/mediacore/integrations/ai"
	"github.com/falkcorp/mediacore/integrations/integrationstest"
	coremetrics "github.com/falkcorp/mediacore/metrics"
	"github.com/falkcorp/mediacore/secrets"
	"github.com/falkcorp/mediacore/storage"

	"github.com/falkcorp/audiobook-organizer/internal/testutil/coremodule"
)

// coreAIGolden is core's AI series golden; its families are named under
// core's own namespace (mediacore_), which an app's Provider replaces.
const coreAIGolden = "integrations/ai/testdata/series.golden"

// headAIFamily matches the Prometheus names of HEAD's AI families: the call
// layer (internal/ai) and the dispatcher (internal/aidispatch). Books' own
// ai_parse_results_total is not one of them.
var headAIFamily = regexp.MustCompile(`\b(ai_dispatch_[a-z_]+|ai_requests_total|ai_request_duration_seconds(_bucket|_sum|_count)?|ai_tokens_total|ai_failures_total)\b`)

// headAIInstrument matches HEAD's OTel instrument names for the same families.
var headAIInstrument = regexp.MustCompile(`"(ai_dispatch\.[a-z_.]+|ai\.requests|ai\.request\.duration|ai\.tokens|ai\.failures)"`)

type seedInstances struct{ rows []integrations.StoredInstance }

func (m *seedInstances) Load(context.Context) ([]integrations.StoredInstance, error) {
	return m.rows, nil
}
func (*seedInstances) Put(context.Context, *storage.Batch, integrations.StoredInstance) (uint64, error) {
	return 0, errors.New("read-only")
}
func (*seedInstances) Delete(context.Context, *storage.Batch, integrations.Ref) error {
	return errors.New("read-only")
}

type seedSecrets struct{}

func (seedSecrets) Get(context.Context, secrets.Name) (secrets.Value, secrets.Meta, error) {
	return secrets.Value{}, secrets.Meta{}, errors.New("none")
}
func (seedSecrets) Meta(context.Context, secrets.Name) (secrets.Meta, error) {
	return secrets.Meta{}, errors.New("none")
}
func (seedSecrets) Stage(context.Context, *storage.Batch, secrets.Write) error {
	return errors.New("none")
}

type seedAudit struct{}

func (seedAudit) RecordIn(context.Context, *storage.Batch, audit.Event) error { return nil }

type seedFakeSettings struct {
	ai.EndpointSettings
}

// seedCoreAIRouter builds a router over two fake endpoints on p's "ai" scope,
// as the kernel does (Provider.Core("ai", ai.ScopeKeys()...)), and drives it so
// every family a dashboard or rule reads has a child: a transient failure that
// benches the first endpoint and fails over to the second (requests, failovers,
// request and slot-wait seconds, tokens, the benched and in-flight gauges), a
// capability no endpoint serves (no_capable), and a structured reply that
// needs one repair turn (structured_repairs). The router stays open for the
// process: its gauges are callbacks.
func seedCoreAIRouter(p *coremetrics.Provider) error {
	ctx := context.Background()
	sc, err := p.Core("ai", ai.ScopeKeys()...)
	if err != nil {
		return fmt.Errorf("ai scope: %w", err)
	}
	failing := coretest.NewFakeAI().ScriptText(coretest.FakeAIStep{
		Err: &integrations.Error{Class: integrations.ClassTransient, Op: "generate", Err: errors.New("contract: 503")}})
	answering := coretest.NewFakeAI().ScriptText(
		coretest.FakeAIStep{Text: "ok", Usage: ai.Usage{InputTokens: 11, OutputTokens: 7}},
		coretest.FakeAIStep{Text: "not json", Usage: ai.Usage{InputTokens: 3, OutputTokens: 2}},
		coretest.FakeAIStep{Text: `{"title":"contract"}`, Usage: ai.Usage{InputTokens: 3, OutputTokens: 2}})
	fakes := map[integrations.InstanceID]*coretest.FakeAI{"contract-primary": failing, "contract-secondary": answering}
	store := &seedInstances{}
	for i, id := range []integrations.InstanceID{"contract-primary", "contract-secondary"} {
		raw, err := json.Marshal(seedFakeSettings{ai.EndpointSettings{Concurrency: 1, TextModel: "contract-model",
			Locality: ai.LocalityLocal, Capabilities: []string{"contract.text"}}})
		if err != nil {
			return err
		}
		var settings map[string]any
		if err := json.Unmarshal(raw, &settings); err != nil {
			return err
		}
		store.rows = append(store.rows, integrations.StoredInstance{Config: integrations.InstanceConfig{
			Ref: integrations.Ref{Kind: integrations.KindAI, Instance: id}, Adapter: "contract.fake_ai", Name: string(id),
			Enabled: true, Priority: i + 1, Origin: integrations.OriginUI, Version: 1, Settings: settings,
		}})
	}
	reg, err := integrations.New(integrations.Options{
		Store: store, NewBatch: func() *storage.Batch { return nil }, Secrets: seedSecrets{}, Audit: seedAudit{},
		Outbound: (&integrationstest.Outbound{}).Func(),
	})
	if err != nil {
		return fmt.Errorf("registry: %w", err)
	}
	schema, err := config.SchemaFor[seedFakeSettings]()
	if err != nil {
		return err
	}
	build := func(_ context.Context, _ integrations.Env, cfg integrations.InstanceConfig) (ai.Backend, error) {
		return fakes[cfg.Ref.Instance], nil
	}
	if err := reg.Register("contract", ai.Adapter(integrations.Meta{ID: "contract.fake_ai", DisplayName: "Contract AI",
		Version: "1.0.0", Settings: schema}, build)); err != nil {
		return fmt.Errorf("register adapter: %w", err)
	}
	if err := reg.Load(ctx, nil); err != nil {
		return fmt.Errorf("load: %w", err)
	}
	r, err := ai.NewRouter(ai.RouterOptions{Registry: reg, Metrics: sc})
	if err != nil {
		return fmt.Errorf("router: %w", err)
	}
	text, err := r.RegisterCapability("contract", ai.CapabilitySpec{ID: "contract.text", Kind: ai.KindText,
		Description: "contract", DataSent: "contract", TypicalRequest: "contract"})
	if err != nil {
		return err
	}
	untick, err := r.RegisterCapability("contract", ai.CapabilitySpec{ID: "contract.unticked", Kind: ai.KindText,
		Description: "contract", DataSent: "contract", TypicalRequest: "contract"})
	if err != nil {
		return err
	}
	r.FreezeCatalog()

	msg := []ai.Message{{Role: ai.RoleUser, Parts: []ai.Part{{Text: "contract"}}}}
	if _, err := r.Generate(ctx, text, ai.TextRequest{Messages: msg}); err != nil {
		return fmt.Errorf("failover call: %w", err)
	}
	if _, err := r.Generate(ctx, untick, ai.TextRequest{Messages: msg}); !errors.Is(err, ai.ErrNoCapableEndpoint) {
		return fmt.Errorf("no-capable call: err %v, want ErrNoCapableEndpoint", err)
	}
	type reply struct {
		Title string `json:"title"`
	}
	if _, _, err := ai.GenerateJSON[reply](ctx, r, text, ai.TextRequest{Messages: msg}); err != nil {
		return fmt.Errorf("structured call: %w", err)
	}
	return nil
}

// coreAIFamilies are core's AI families under this app's namespace, read from
// core's golden: family name to type.
func coreAIFamilies(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	for name, row := range coreAIGoldenRows(t) {
		out[name] = row[0]
	}
	return out
}

// coreAILabels are the same families' label names, sorted.
func coreAILabels(t *testing.T) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for name, row := range coreAIGoldenRows(t) {
		var labels []string
		if len(row) > 1 && row[1] != "" {
			labels = strings.Split(row[1], ",")
		}
		slices.Sort(labels)
		out[name] = labels
	}
	return out
}

// coreAIGoldenRows reads core's AI golden: family (under this app's
// namespace) to its type and label columns.
func coreAIGoldenRows(t *testing.T) map[string][]string {
	t.Helper()
	f, err := os.Open(coremodule.File(t, coreAIGolden))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close() //nolint:errcheck
	out := map[string][]string{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		cols := strings.Split(line, "\t")
		name, ok := strings.CutPrefix(cols[0], "mediacore_")
		if !ok || len(cols) < 2 {
			t.Fatalf("%s: unexpected row %q", coreAIGolden, line)
		}
		out["audiobook_organizer_"+name] = cols[1:]
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	if len(out) < 10 {
		t.Fatalf("%s holds %d families; the reader is broken", coreAIGolden, len(out))
	}
	return out
}

// TestAIDashboardUsesGoldenNames: every AI metric a panel of the AI dashboard
// reads is a family in this app's golden (books' ai_parse_results_total) or in
// core's AI golden (<namespace>_ai_*), a histogram through its _bucket, _sum or
// _count samples, so a rename that forgets the dashboard fails here instead of
// leaving a panel empty.
func TestAIDashboardUsesGoldenNames(t *testing.T) {
	raw, err := os.ReadFile("../../deploy/grafana/dashboards/audiobook-organizer-ai.json")
	if err != nil {
		t.Fatal(err)
	}
	var dash struct {
		Panels []struct {
			Title   string `json:"title"`
			Targets []struct {
				Expr string `json:"expr"`
			} `json:"targets"`
		} `json:"panels"`
	}
	if err := json.Unmarshal(raw, &dash); err != nil {
		t.Fatalf("dashboard is not valid JSON: %v", err)
	}
	types := coreAIFamilies(t)
	for _, r := range mustGolden(t) {
		types[r.name] = r.typ
	}
	nameRE := regexp.MustCompile(`\b(?:audiobook_organizer_)?ai_[a-z_]+\b`)
	seen := 0
	for _, p := range dash.Panels {
		for _, tg := range p.Targets {
			for _, name := range nameRE.FindAllString(tg.Expr, -1) {
				seen++
				base := name
				for _, suf := range []string{"_bucket", "_sum", "_count"} {
					if trimmed, ok := strings.CutSuffix(name, suf); ok && types[trimmed] == "histogram" {
						base = trimmed
					}
				}
				if _, ok := types[base]; !ok {
					t.Errorf("panel %q reads %s, which is not a golden family (this app's or core's AI golden)", p.Title, name)
				}
			}
		}
	}
	if len(dash.Panels) < 10 || seen == 0 {
		t.Errorf("dashboard has %d panels and %d AI names; the check is not reading it", len(dash.Panels), seen)
	}
}

// TestNoHEADAIFamilies: HEAD's AI families (internal/ai's ai_requests_total,
// ai_request_duration_seconds, ai_tokens_total, ai_failures_total and
// internal/aidispatch's ai_dispatch_*) became core's router families at the
// F7-09 flip. None may come back: not on the served scrape, not in this app's
// golden, not as an instrument name in Go source, and not in a dashboard or
// Prometheus rule under deploy/ (a reference there is a blank panel or a
// silent alert).
func TestNoHEADAIFamilies(t *testing.T) {
	for name := range scrape(t) {
		if headAIFamily.MatchString(name) {
			t.Errorf("the served scrape exports HEAD's AI family %s", name)
		}
	}
	core := 0
	for name := range scrape(t) {
		if strings.HasPrefix(name, "audiobook_organizer_ai_") {
			core++
		}
	}
	if core == 0 {
		t.Error("no audiobook_organizer_ai_* family on the served scrape: the router seed did not reach it, so this test proves nothing")
	}
	for _, r := range mustGolden(t) {
		if headAIFamily.MatchString(r.name) {
			t.Errorf("%s lists HEAD's AI family %s", goldenPath, r.name)
		}
	}
	scanned := 0
	for _, dir := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(repoRoot, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if d.Name() == "testdata" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			src, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			scanned++
			if m := headAIInstrument.Find(src); m != nil {
				t.Errorf("%s names HEAD's AI instrument %s", path, m)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if scanned < 300 {
		t.Fatalf("scanned %d Go files; the walker is broken", scanned)
	}
	refs, _, _ := deployReferences(t)
	for _, r := range refs {
		if headAIFamily.MatchString(r.name) {
			t.Errorf("%s references HEAD's AI family %s", r.where, r.name)
		}
	}
}
