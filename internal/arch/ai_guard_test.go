// file: internal/arch/ai_guard_test.go
// guid: 978462ae-b706-482d-b878-4b12387747d8

package arch

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// TestGuard_NoAIBackendCallsOutsideTheDispatcher is PLAN section 7 item 1: it
// fails when non-test Go code outside the allowlist talks to an AI backend
// without going through core's AI router (books' calls go through
// internal/books/aicall). It lived in internal/aidispatch, HEAD's dispatcher,
// until the F7-09 flip deleted that package and moved it here unchanged in its
// rules (scope D section 2 step 7).
//
// It parses source with go/parser, the pattern of
// internal/books/store/mock_store_override_test.go, because the rule is
// structural: an import path, a selector chain on a client, a path literal.
// golangci-lint cannot carry it (CI runs it with --enable-only nolintlint).
//
// Rules, any one of which is a bypass:
//  1. importing github.com/openai/openai-go (any major version);
//  2. a selector chain ending .Chat.Completions.New, .Embeddings.New,
//     .Audio.Transcriptions.New or .Files.New, or passing through .Batches.;
//  3. a string literal that is exactly a Whisper-server or Ollama API path.
//     "/api/tags" is included even though it lists models rather than running
//     inference: it is still a direct call to an AI host that bypasses the
//     endpoint list, and PR 2's status API is where it belongs.
var guardPathLiterals = map[string]bool{
	"/transcribe-batch":        true,
	"/transcribe":              true,
	"/v1/audio/transcriptions": true,
	"/api/pull":                true,
	"/api/tags":                true,
	"/api/show":                true,
	"/api/embed":               true,
	"/api/embeddings":          true,
	"/api/chat":                true,
	"/api/generate":            true,
}

var guardSelectorSuffixes = []string{
	".Chat.Completions.New",
	".Embeddings.New",
	".Audio.Transcriptions.New",
	".Files.New",
}

// guardAllowlist is the RATCHET: every file that bypassed the dispatcher on
// the day this guard landed, shrunk as each moved onto it. The F7-09 flip
// deleted internal/ai's transports (the router's adapters replace them), so
// what is left is benchmark code, the status API's Ollama tag probe and the
// Whisper transport transcription still runs on.
//
// Never add an entry. New AI work goes through core's router.
var guardAllowlist = map[string]string{
	// Benchmark code, behind the `bench` build tag. Exempt permanently (PLAN
	// decision 8): it measures a raw backend on purpose, never runs in a
	// production build, and routing it through the dispatcher would measure
	// the dispatcher instead.
	"cmd/dedup_bench.go":        "bench build tag: raw-backend benchmark",
	"cmd/dedup_bench_batch.go":  "bench build tag: raw-backend benchmark",
	"cmd/dedup_bench_pass2.go":  "bench build tag: raw-backend benchmark",
	"cmd/dedup_bench_runner.go": "bench build tag: raw-backend benchmark",
	"cmd/dedup_bench_status.go": "bench build tag: raw-backend benchmark",
	"internal/server/bench.go":  "bench build tag: raw-backend benchmark",

	// The /ai/backends/status probe of a local instance's Ollama tag list.
	"internal/server/handlers/aibackends/aibackends.go": "status API: /api/tags probe of local ai instances",

	// Whisper transport (until transcription moves onto the router's
	// books.whisper_* adapters).
	"internal/transcribe/remote.go": "PR 3: /transcribe and /transcribe-batch",
}

// guardAllowlistCeiling may only go DOWN. Raising it to fit a new entry is the
// exact change this test exists to stop.
const guardAllowlistCeiling = 8

// guardExemptDirs are permanent exemptions, not ratchet entries.
//
//   - core/integrations/ai/openai is the platform core's OpenAI-compatible
//     adapter, the transport beneath core's own router (platform-core F7-03).
//     It is the one directory of the core module that may hold the SDK, and
//     core enforces that itself: archtest.NoAISDKOutsideAdapters fails when any
//     other core package imports openai-go, and fails when this directory stops
//     importing it, so the exemption cannot go stale unnoticed. The exemption
//     is the directory subtree (a trailing slash and a prefix match, see
//     TestGuard_ExemptDirsAreExact): the adapter's files and those of any
//     subdirectory of it are exempt, a sibling such as openaix/ is not, and the
//     rest of core/ stays under every rule here, so a raw .Chat.Completions
//     call or an /api/tags literal anywhere else in core still fails.
//   - internal/books/adapters/whisper is books' own pair of transcription
//     adapters of core's ai kind (books.whisper_server, books.whisper_local;
//     F7-09 T4). Like core's OpenAI adapter it is a transport beneath the
//     router: it implements ai.Backend and ai.Transcriber, and the router (the
//     dispatcher's successor) owns pacing, failover and the bench, while the
//     adapter only speaks the worker's wire protocol, so it must hold the
//     /transcribe path literals. It is the transport that replaces
//     internal/transcribe/remote.go, which stays a ratchet entry until the F7
//     flip deletes it. The exemption is the directory subtree, and
//     TestGuard_NoAIBackendCallsOutsideTheDispatcher fails when an exempt
//     directory stops bypassing anything, so it cannot go stale unnoticed.
var guardExemptDirs = []string{
	"core/integrations/ai/openai/",
	"internal/books/adapters/whisper/",
}

var guardSkipDirs = map[string]bool{
	".git": true, ".worktrees": true, "node_modules": true, "web": true,
	"vendor": true, "testdata": true, ".standards": true, ".claude": true, "dist": true,
}

func TestGuard_NoAIBackendCallsOutsideTheDispatcher(t *testing.T) {
	root := repoRoot(t)

	if n := len(guardAllowlist); n > guardAllowlistCeiling {
		t.Fatalf("guard allowlist has %d entries, ceiling %d: the list may only shrink", n, guardAllowlistCeiling)
	}

	scanned := 0
	found := map[string][]string{}
	err := filepath.WalkDir(root, func(path string, de fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if de.IsDir() {
			if path != root && (guardSkipDirs[de.Name()] || strings.HasPrefix(de.Name(), ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		scanned++
		v, perr := guardViolationsInFile(path)
		if perr != nil {
			t.Errorf("parse %s: %v", rel, perr)
			return nil
		}
		if len(v) > 0 {
			found[rel] = v
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}

	// Positive control: a walker that scanned nothing, or the wrong tree,
	// would report zero violations and pass forever.
	if scanned < 300 {
		t.Fatalf("scanned only %d Go files under %s; the walker is broken, not the code", scanned, root)
	}

	var bad []string
	exemptUsed := map[string]bool{}
	for rel, v := range found {
		if guardIsExempt(rel) {
			for _, d := range guardExemptDirs {
				if strings.HasPrefix(rel, d) {
					exemptUsed[d] = true
				}
			}
			continue
		}
		if _, ok := guardAllowlist[rel]; ok {
			continue
		}
		bad = append(bad, rel+": "+strings.Join(v, "; "))
	}
	sort.Strings(bad)
	if len(bad) > 0 {
		t.Errorf("%d file(s) call an AI backend without core's AI router. Route the work through "+
			"a registered capability on the router (books: internal/books/aicall); do NOT add to guardAllowlist:\n\t%s",
			len(bad), strings.Join(bad, "\n\t"))
	}

	// An exempt directory that no file in it bypasses through is a stale
	// exemption: it would silently admit a future bypass added there.
	for _, d := range guardExemptDirs {
		if !exemptUsed[d] {
			t.Errorf("guardExemptDirs entry %q no longer holds any backend call; delete the exemption", d)
		}
	}

	// Ratchet: an entry whose file no longer bypasses anything must be removed
	// (and the ceiling lowered), or the list stops shrinking.
	var stale []string
	for rel := range guardAllowlist {
		if len(found[rel]) == 0 {
			stale = append(stale, rel)
		}
	}
	sort.Strings(stale)
	if len(stale) > 0 {
		t.Errorf("guardAllowlist entries that no longer bypass the dispatcher (or no longer exist); "+
			"delete them and lower guardAllowlistCeiling:\n\t%s", strings.Join(stale, "\n\t"))
	}
}

// The rules themselves, against synthetic source, so a rule that silently
// stops matching cannot hide behind the allowlist.
func TestGuard_RulesMatch(t *testing.T) {
	cases := map[string]string{
		"import": `package p
import "github.com/openai/openai-go/v3"
var _ = openai.Error{}`,
		"chat": `package p
func f(c client) { c.Chat.Completions.New(nil, nil) }`,
		"embed": `package p
func f(c client) { c.inner.Embeddings.New(nil, nil) }`,
		"batches": `package p
func f(c client) { c.Batches.Get(nil, "id") }`,
		"literal": `package p
var u = base + "/transcribe-batch"`,
	}
	for name, src := range cases {
		f, err := parser.ParseFile(token.NewFileSet(), name+".go", src, 0)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(guardViolations(f)) == 0 {
			t.Errorf("%s: rule did not fire on:\n%s", name, src)
		}
	}
	clean := `package p
import "net/http"
var route = "/api/v1/transcribe/status"
func f(c client) { c.Chat.Messages.List(); http.Get(route) }`
	f, err := parser.ParseFile(token.NewFileSet(), "clean.go", clean, 0)
	if err != nil {
		t.Fatal(err)
	}
	if v := guardViolations(f); len(v) > 0 {
		t.Errorf("clean source flagged: %v", v)
	}
}

// TestGuard_ExemptDirsAreExact pins what the exemptions cover. The scan test
// above cannot: nothing else under core/ violates a rule today, so an
// exemption widened to "core/" would still pass it.
func TestGuard_ExemptDirsAreExact(t *testing.T) {
	for rel, want := range map[string]bool{
		"internal/aidispatch/classify.go":              false, // HEAD's dispatcher, deleted at the F7-09 flip
		"core/integrations/ai/openai/adapter.go":       true,
		"core/integrations/ai/openai/batch.go":         true,
		"core/integrations/ai/openai/internal/x.go":    true,  // the directory subtree, not just its own files
		"core/integrations/ai/router.go":               false, // the router itself talks to Backend, not the SDK
		"core/integrations/ai/openaix/adapter.go":      false, // a look-alike sibling, the trailing slash matters
		"core/integrations/ai/openai.go":               false,
		"core/integrations/providerhttp/client.go":     false,
		"core/archtest/ai_sdk.go":                      false,
		"internal/ai/openai_batch.go":                  false, // deleted at the F7-09 flip
		"internal/aidispatchx/dispatch.go":             false,
		"internal/books/adapters/whisper/server.go":    true,
		"internal/books/adapters/whisper/sub/x.go":     true,  // the directory subtree
		"internal/books/adapters/whisperx/server.go":   false, // a look-alike sibling
		"internal/books/adapters/metadata/x.go":        false, // the other adapters stay under every rule
		"internal/transcribe/remote.go":                false, // ratchet entry, not an exemption
		"cmd/dedup_bench.go":                           false,
		"other/core/integrations/ai/openai/adapter.go": false, // anchored at the repo root
	} {
		if got := guardIsExempt(rel); got != want {
			t.Errorf("guardIsExempt(%q) = %v, want %v", rel, got, want)
		}
	}
}

func guardIsExempt(rel string) bool {
	for _, d := range guardExemptDirs {
		if strings.HasPrefix(rel, d) {
			return true
		}
	}
	return false
}

func guardViolationsInFile(path string) ([]string, error) {
	f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	return guardViolations(f), nil
}

func guardViolations(f *ast.File) []string {
	seen := map[string]bool{}
	var out []string
	add := func(s string) {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	for _, imp := range f.Imports {
		p, _ := strconv.Unquote(imp.Path.Value)
		if p == "github.com/openai/openai-go" || strings.HasPrefix(p, "github.com/openai/openai-go/") {
			add("imports " + p)
		}
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.SelectorExpr:
			chain := selectorChain(x)
			for _, s := range guardSelectorSuffixes {
				if strings.HasSuffix(chain, s) {
					add("calls " + s)
				}
			}
			if strings.Contains(chain+".", ".Batches.") {
				add("uses .Batches.")
			}
		case *ast.BasicLit:
			if x.Kind == token.STRING {
				if v, err := strconv.Unquote(x.Value); err == nil && guardPathLiterals[v] {
					add("path literal " + v)
				}
			}
		}
		return true
	})
	return out
}

// selectorChain renders a.b.c for a selector expression, with "?" standing
// in for any non-identifier base (a call result, an index).
func selectorChain(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.SelectorExpr:
		return selectorChain(x.X) + "." + x.Sel.Name
	default:
		return "?"
	}
}
