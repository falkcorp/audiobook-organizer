// file: internal/books/preview_reads_guard_test.go
// guid: 90af5fb6-c7c0-4937-8f49-9ff6019161aa

package books

import (
	"slices"
	"strings"
	"testing"

	"github.com/falkcorp/mediacore/tasks"
)

// THE PREVIEW-READS GUARD.
//
// A kind that declares Effects.PreviewReads has its dry runs (Preview runs)
// dispatched with no write claims: beside its own Live runs, beside every
// writer of the same resources and past a stand-down of its ConcurrencyKey.
// Core refuses what it can see at run time (every Writer.Do, a stand-down, a
// Live child), but not a store call the body makes directly, so the promise
// that a dry run writes nothing is the app's to measure, kind by kind, before
// the kind opts in.
//
// previewReadsProofs is every opted-in kind, by exact kind or by prefix ending
// in "*", with the test that measures its dry run against a real store and
// finds no write. A kind that opts in without a row fails; a row that names
// no registered opted-in kind fails, so the list stays true.
var previewReadsProofs = map[string]string{
	// Every Repairs fixer's plan: internal/plugins/maintenance
	// TestFixerPlans_WriteNothing runs each registered fixer's Plan on its
	// fixture (each finds rows) and measures the store's committed keys, a
	// digest of every key and value, and the fixture's files. Its guard fails
	// a fixer the table does not list, so every books.repairs.* kind is
	// covered.
	"books.repairs.*": "TestFixerPlans_WriteNothing (internal/plugins/maintenance)",

	// The maintenance kinds the fix groups dry-run, each measured by its own
	// case there.
	"books.maintenance.author-conjunction-repair":    maintenancePreviewProof,
	"books.maintenance.author-id-repair":             maintenancePreviewProof,
	"books.maintenance.author-path-link":             maintenancePreviewProof,
	"books.maintenance.author-strip-merge":           maintenancePreviewProof,
	"books.maintenance.cleanup-series":               maintenancePreviewProof,
	"books.maintenance.fix-author-narrator-swap":     maintenancePreviewProof,
	"books.maintenance.fix-read-by-narrator":         maintenancePreviewProof,
	"books.maintenance.fix-version-groups":           maintenancePreviewProof,
	"books.maintenance.name-identifiers-backfill":    maintenancePreviewProof,
	"books.maintenance.normalize-primary-flags":      maintenancePreviewProof,
	"books.maintenance.recompute-book-aggregates":    maintenancePreviewProof,
	"books.maintenance.repoint-version-primary":      maintenancePreviewProof,
	"books.maintenance.resolve-production-authors":   maintenancePreviewProof,
	"books.maintenance.series-denumber":              maintenancePreviewProof,
	"books.maintenance.series-phantom-repair":        maintenancePreviewProof,
	"books.maintenance.split-joined-narrators":       maintenancePreviewProof,
	"books.maintenance.tag-backfill":                 maintenancePreviewProof,
	"books.maintenance.title-backfill":               maintenancePreviewProof,
	"books.maintenance.title-repair":                 maintenancePreviewProof,
	"books.maintenance.version-group-primary-repair": maintenancePreviewProof,
}

// maintenancePreviewProof runs each kind's native definition in Preview, over
// a real store, on a fixture where it finds work, and measures no write; the
// same kind Live on that fixture is seen to write.
const maintenancePreviewProof = "TestMaintenancePreviews_WriteNothing (internal/plugins/maintenance)"

func previewReadsProofOf(k tasks.Kind) (string, bool) {
	for pat := range previewReadsProofs {
		if p, ok := strings.CutSuffix(pat, "*"); ok && strings.HasPrefix(string(k), p) || pat == string(k) {
			return pat, true
		}
	}
	return "", false
}

func TestPreviewReadsGuard_EveryOptedInKindHasAProof(t *testing.T) {
	kinds := registeredBooksKinds(t)
	used := map[string]bool{}
	var optedIn []tasks.Kind
	for k, d := range kinds {
		if !tasks.CommonOf(d).Effects.IsPreviewReads() {
			continue
		}
		optedIn = append(optedIn, k)
		pat, ok := previewReadsProofOf(k)
		if !ok {
			t.Errorf("%s declares Effects.PreviewReads with no row in previewReadsProofs: measure its dry run against a real store (no key written) and list the test", k)
			continue
		}
		used[pat] = true
	}
	for pat := range previewReadsProofs {
		if !used[pat] {
			t.Errorf("previewReadsProofs lists %q but no registered kind it names declares Effects.PreviewReads: remove the row", pat)
		}
	}
	slices.Sort(optedIn)
	if len(optedIn) == 0 {
		t.Fatal("no registered books kind declares Effects.PreviewReads: the Repairs fixers' plans should")
	}
	t.Logf("%d kinds opted in", len(optedIn))
}
