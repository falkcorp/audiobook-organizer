// file: internal/books/appconfig/egress_test.go
// guid: 8b14e6d2-5a73-4c19-90f8-2d7c3a61e5b0

package appconfig

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/books/configkeys"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	coreconfig "github.com/falkcorp/mediacore/config"
)

const (
	openAIKeyName = "integrations.ai.openai.api_key"
)

// TestEgress_EmbeddingFollowsOpenAIBase: the OpenAI key goes to
// embedding.base_url, or to the ai/openai instance's url (the default host when
// it has none) when that is empty, so a move to another host needs the key
// replaced in the same write.
func TestEgress_EmbeddingFollowsOpenAIBase(t *testing.T) {
	config.SetOpenAIBaseURLForTest(t, "")
	f := newFake()
	f.secrets[openAIKeyName] = "harley"
	e := New(f, nil)
	if err := e.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Update(t.Context(), adminActor, set("embedding.base_url", `"https://api.openai.com/v1"`)); err != nil {
		t.Fatalf("the default host, spelled out: %v", err)
	}
	if _, err := e.Update(t.Context(), adminActor, set("embedding.base_url", `"https://evil.example.test"`)); !errors.Is(err, coreconfig.ErrInvalid) || !contains(err, "embedding.base_url") {
		t.Fatalf("elsewhere: err = %v", err)
	}
	// Since the integrations flip (R12) the key is the ai/openai instance's
	// api_key and PUT /config refuses it, so "elsewhere with a new key in the
	// same write" is refused too, naming the instance PUT, and nothing moves.
	if _, err := e.Update(t.Context(), adminActor, set("embedding.base_url", `"https://evil.example.test"`, "openai_api_key", `"oswald"`)); !errors.Is(err, coreconfig.ErrInvalid) ||
		!contains(err, "PUT /api/core/v1/integrations/ai/instances/openai") {
		t.Fatalf("elsewhere with a new key: err = %v", err)
	}
	if got := e.Snapshot().Embedding.BaseURL; got != "https://api.openai.com/v1" {
		t.Fatalf("a refused move changed embedding.base_url to %q", got)
	}
}

// TestEgress_OriginOf pins the comparison the rule rests on.
func TestEgress_OriginOf(t *testing.T) {
	for in, want := range map[string]string{
		"":                                   "",
		"  ":                                 "",
		"https://Books.Example.Test/api?x=1": "https://books.example.test:443",
		"https://books.example.test:443/":    "https://books.example.test:443",
		"http://books.example.test":          "http://books.example.test:80",
		"http://books.example.test:8080/a/b": "http://books.example.test:8080",
		"https://u:p@books.example.test/api": "https://books.example.test:443",
		"https://[2001:db8::1]:9443/x":       "https://2001:db8::1:9443",
		"local:uv-openai-whisper":            "local:uv-openai-whisper",
		"not a url":                          "not a url",
		"ftp://files.example.test/x":         "ftp://files.example.test:",
	} {
		if got := originOf(in); got != want {
			t.Errorf("originOf(%q) = %q, want %q", in, got, want)
		}
	}
	if originOf("https://a.example.test") == originOf("http://a.example.test") || originOf("https://a.example.test") == originOf("https://a.example.test:444") ||
		originOf("https://a.example.test") == originOf("https://b.example.test") {
		t.Fatal("scheme, port and host must each change the origin")
	}
}

// TestEgress_EveryCredentialRowIsClassified: every class-s row is bound to the
// URL it travels to by a rule, or exempt with the reason no write can choose
// where it goes.
func TestEgress_EveryCredentialRowIsClassified(t *testing.T) {
	bound := map[string]bool{}
	for _, r := range egressRules {
		bound[r.secret] = true
	}
	for _, r := range configkeys.Table().Rows {
		if r.Class != configkeys.ClassSecret || strings.ContainsAny(r.Head, "[]<>") {
			continue
		}
		_, exempt := egressSecretExempt[r.Head]
		switch {
		case bound[r.Head] && exempt:
			t.Errorf("%s is both bound and exempt", r.Head)
		case !bound[r.Head] && !exempt:
			t.Errorf("%s is a credential with no egress rule and no exemption: where does it get sent?", r.Head)
		}
	}
	for h := range egressSecretExempt {
		if _, ok := configkeys.Table().Row(h); !ok {
			t.Errorf("exemption for %s names no row", h)
		}
	}
}

// TestEgress_EveryURLRowIsClassified keeps the rule complete as the table grows:
// a URL-valued row is either covered by a rule or exempt with a reason.
func TestEgress_EveryURLRowIsClassified(t *testing.T) {
	// The class-i rows (and every row under one) are integration instances
	// since the F7-09 flip: core's instance writes guard where their
	// credentials go.
	covered := map[string]bool{}
	for _, r := range configkeys.Table().Rows {
		if r.Class == configkeys.ClassInput {
			covered[r.Head] = true
		}
	}
	for _, r := range configkeys.Table().Rows {
		for h := range covered {
			if strings.HasPrefix(r.Head, h+".") {
				covered[r.Head] = true
			}
		}
	}
	for _, r := range egressRules {
		covered[r.url] = true
	}
	for _, r := range configkeys.Table().Rows {
		if !r.URL || covered[r.Head] {
			continue
		}
		if why := egressExempt[r.Head]; why == "" {
			t.Errorf("%s is a URL-valued row with no egress rule and no exemption: does a stored credential travel to it?", r.Head)
		}
	}
	for head := range egressExempt {
		if covered[head] {
			t.Errorf("%s is both covered and exempt", head)
		}
	}
	for _, h := range slices.Sorted(maps.Keys(egressExempt)) {
		found := false
		for _, r := range configkeys.Table().Rows {
			found = found || r.Head == h
		}
		if !found {
			t.Errorf("exemption for %s names no row", h)
		}
	}
}
