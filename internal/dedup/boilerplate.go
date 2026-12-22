// file: internal/dedup/boilerplate.go
// guid: 2349d60e-e5e8-4c03-b3a7-0123a0b0bf36

package dedup

import (
	"slices"
	"strings"
	"sync"

	"github.com/falkcorp/audiobook-organizer/internal/boilerplate"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/util"
)

// boilerplateTitlePatterns / boilerplateTitlePrefixPatterns are the compiled-in
// DEFAULT sets, now owned by the shared leaf package internal/boilerplate so the
// offline mining rules (internal/dedup/dataset, which cannot import this package
// without an import cycle) can reuse the exact same list. These defaults are
// ALWAYS active — config extras (config.DedupBoilerplateConfig, INIT-4 T5) only
// APPEND to them, never replace them (spec
// docs/specs/2026-07-10-filtering-search-design.md Decision 8: a replace escape
// hatch would let a misconfigured deployment silently drop all Audible/publisher
// suppression and re-open the dedup false-positive bug this list exists to
// prevent).
var boilerplateTitlePatterns = boilerplate.DefaultTitlePatterns

var boilerplateTitlePrefixPatterns = boilerplate.DefaultPrefixPatterns

// boilerplateInit guards the one-time build of effectiveTitlePatterns /
// effectivePrefixPatterns from the compiled-in defaults above plus any
// config.AppConfig.DedupBoilerplate extras. Loading once (rather than on
// every isBoilerplateTitle call) keeps the hot per-book scan path lock-free
// after startup — isBoilerplateTitle is called from the AcoustIDScan
// per-pair gates, which must stay a fast, deterministic, non-blocking
// function (see the emitShards/bookCacheMu design notes in engine.go).
var boilerplateInit sync.Once

// effectiveTitlePatterns / effectivePrefixPatterns are the normalized
// pattern sets isBoilerplateTitle actually matches against: the compiled-in
// defaults ALWAYS present, plus normalized config extras appended (never
// replacing). Populated once by loadBoilerplatePatterns.
var effectiveTitlePatterns []string
var effectivePrefixPatterns []string

// loadBoilerplatePatterns builds effectiveTitlePatterns/effectivePrefixPatterns
// from the compiled-in defaults plus normalized config extras (read from
// config.Snapshot().DedupBoilerplate). Always starts from the full
// compiled-in slices — config can only APPEND, never replace or remove a
// default pattern (Decision 8). Empty/whitespace-only extras are dropped so
// an empty config entry can never become a match-everything pattern. With no
// configured extras (the default, empty DedupBoilerplateConfig), the
// effective sets are byte-identical to the compiled-in defaults.
func loadBoilerplatePatterns() {
	effectiveTitlePatterns = append([]string(nil), boilerplateTitlePatterns...)
	effectivePrefixPatterns = append([]string(nil), boilerplateTitlePrefixPatterns...)

	cfg := config.Snapshot()
	for _, p := range cfg.DedupBoilerplate.ExtraTitlePatterns {
		normalized := util.NormalizeTitle(util.CollapseSpaces(p))
		if normalized == "" {
			continue
		}
		effectiveTitlePatterns = append(effectiveTitlePatterns, normalized)
	}
	for _, p := range cfg.DedupBoilerplate.ExtraPrefixPatterns {
		normalized := util.NormalizeTitle(util.CollapseSpaces(p))
		if normalized == "" {
			continue
		}
		effectivePrefixPatterns = append(effectivePrefixPatterns, normalized)
	}
}

// IsBoilerplateTitle is isBoilerplateTitle (defaults plus the deployment's
// configured extras) for the ops outside this package.
func IsBoilerplateTitle(title string) bool { return isBoilerplateTitle(title) }

func isBoilerplateTitle(title string) bool {
	boilerplateInit.Do(loadBoilerplatePatterns)

	normalized := util.NormalizeTitle(util.CollapseSpaces(title))
	if normalized == "" {
		return false
	}
	if slices.Contains(effectiveTitlePatterns, normalized) {
		return true
	}
	for _, pattern := range effectivePrefixPatterns {
		if strings.HasPrefix(normalized, pattern+" ") {
			return true
		}
	}
	return false
}
