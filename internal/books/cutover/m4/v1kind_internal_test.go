// file: internal/books/cutover/m4/v1kind_internal_test.go
// version: 0.1.0
// guid: 3e9b7c21-6d48-4f05-a1c3-9b2e8d7f4a60
// last-edited: 2026-12-07

package m4

import (
	"strings"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/books/cutover/kindrename"
)

// rehearsalV1Types are the v1 operation types of the 2026-12-07 production
// copy that failed the kind grammar as written (414 rows, all quarantined).
var rehearsalV1Types = []string{
	"cleanup_activity_log", "metadata_candidate_fetch", "itunes_sync", "reconcile_scan",
	"batch_save_to_files", "missing_file_repair", "bulk_write_back", "itunes_import",
	"itunes_path_repair", "bulk_metadata_fetch", "composer_tag_scan",
	"maintenance:normalize-primary-flags", "maintenance:backfill-sync-ids", "maintenance:fix-file-modes",
	"maintenance:purge-unknown-author-duplicates", "maintenance:scan-composer-tags", "diagnostics_ai",
	"diagnostics_export", "maintenance:scan-duration-mismatch", "maintenance:backfill-itunes-positions",
	"itunes_path_reconcile", "maintenance:repair-missing-files",
}

// Every v1 type the production copy holds gets a kind: the one its def ID
// spelling names, or a retired one. None is quarantined for the grammar.
func TestV1Kind_RehearsalTypesAllImport(t *testing.T) {
	for _, typ := range rehearsalV1Types {
		if _, err := kindrename.Resolve(typ); err == nil {
			t.Errorf("%s: resolves as written; the list is stale", typ)
		}
		k, renamed, err := v1Kind(typ)
		if err != nil {
			t.Errorf("%s: %v", typ, err)
			continue
		}
		if !renamed {
			t.Errorf("%s: kind %s without the rename recorded", typ, k)
		}
		t.Logf("%-46s -> %s", typ, k)
	}
	// A type that resolves as written is not renamed.
	if _, renamed, err := v1Kind("library.scan"); err != nil || renamed {
		t.Errorf("library.scan: renamed %v, %v", renamed, err)
	}
	// One the respelling cannot rescue still fails.
	if _, _, err := v1Kind("Ünicode type"); err == nil || !strings.Contains(err.Error(), "not a valid kind") {
		t.Errorf("an unrescuable type: %v, want the grammar refusal", err)
	}
}
