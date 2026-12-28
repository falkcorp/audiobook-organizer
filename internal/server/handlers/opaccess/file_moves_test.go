// file: internal/server/handlers/opaccess/file_moves_test.go
// guid: 7d20b6e1-4c93-4f58-b2a9-e51c0d83f764

package opaccess

import (
	"fmt"
	"strings"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/config"
)

func TestFileMoveStartPermissions(t *testing.T) {
	organize := []auth.Permission{auth.PermLibraryOrganize}
	cases := []struct {
		name   string
		defID  string
		params string
		want   []auth.Permission
	}{
		// batch save: organize
		{"batch save with organize", BatchSaveDefID, `{"book_ids":["b1"],"organize":true}`, organize},
		{"batch save native kind with organize", BatchSaveNativeKind, `{"book_ids":["b1"],"organize":true}`, organize},
		{"batch save tags only", BatchSaveDefID, `{"book_ids":["b1"],"organize":false}`, nil},
		{"batch save organize omitted", BatchSaveDefID, `{"book_ids":["b1"],"force":true}`, nil},
		// encoding/json matches field names case-insensitively, so the run
		// honors a spelling a map lookup would not see.
		{"batch save Organize spelling", BatchSaveDefID, `{"Organize":true}`, organize},
		{"batch save ORGANIZE spelling", BatchSaveDefID, `{"ORGANIZE":true}`, organize},
		// batch save ignores rename (the run has no such field)
		{"batch save rename is not read", BatchSaveDefID, `{"rename":true}`, nil},
		// bulk write-back: rename
		{"bulk write-back with rename", BulkWriteBackDefID, `{"book_ids":["b1"],"rename":true}`, organize},
		{"bulk write-back native kind with rename", BulkWriteBackNativeKind, `{"rename":true}`, organize},
		{"bulk write-back Rename spelling", BulkWriteBackDefID, `{"Rename":true}`, organize},
		{"bulk write-back tags only", BulkWriteBackDefID, `{"book_ids":["b1"],"rename":false}`, nil},
		{"bulk write-back organize is not read", BulkWriteBackDefID, `{"organize":true}`, nil},
		// queued single-book apply
		{"apply-when-scanned write-back with rename", ApplyWhenScannedDefID, `{"kind":"write-back","book_id":"b1","rename":true}`, organize},
		{"apply-when-scanned native kind with rename", ApplyWhenScannedNativeKind, `{"kind":"write-back","book_id":"b1","rename":true}`, organize},
		{"apply-when-scanned tags only", ApplyWhenScannedDefID, `{"kind":"write-back","book_id":"b1"}`, nil},
		{"apply-when-scanned rename false", ApplyWhenScannedDefID, `{"kind":"write-back","book_id":"b1","rename":false}`, nil},
		// absent params ask for nothing; params the run could not read fail closed
		{"empty params", BatchSaveDefID, ``, nil},
		{"null params", BulkWriteBackDefID, `null`, nil},
		{"empty object", BatchSaveDefID, `{}`, nil},
		{"unreadable params", BatchSaveDefID, `{"organize":`, organize},
		{"wrong type", BulkWriteBackDefID, `{"rename":"yes"}`, organize},
		{"not an object", ApplyWhenScannedDefID, `[1]`, organize},
		// any other definition is not this rule's
		{"another def", "library.organize", `{"organize":true,"rename":true}`, nil},
		{"unknown def", "nope.missing", `{"organize":true}`, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := FileMoveStartPermissions(tc.defID, []byte(tc.params))
			if len(got) != len(tc.want) || (len(got) == 1 && got[0] != tc.want[0]) {
				t.Fatalf("FileMoveStartPermissions(%q, %s) = %v, want %v", tc.defID, tc.params, got, tc.want)
			}
		})
	}
}

// An apply's rename is decided by the caller's permission when the run starts,
// and the run's rename param is that decision. A start that carries none has
// not decided, so it asks library.organize whatever auto_rename_on_apply says
// now: the setting can change between the start and the run, so the rule must
// not read it (it would let an unstamped run rename for a caller who may not).
// rename:false is "tags only" and asks nothing.
func TestFileMoveStartPermissions_UnstatedApplyRenameIsARequest(t *testing.T) {
	organize := []auth.Permission{auth.PermLibraryOrganize}
	cases := []struct {
		name   string
		defID  string
		params string
		want   []auth.Permission
	}{
		// the cached bulk apply
		{"batch apply, rename unset", BatchApplyCachedDefID, `{"book_ids":["b1"]}`, organize},
		{"batch apply native kind, rename unset", BatchApplyCachedNativeKind, `{"book_ids":["b1"]}`, organize},
		{"batch apply, no params", BatchApplyCachedDefID, ``, organize},
		{"batch apply, null rename", BatchApplyCachedDefID, `{"rename":null}`, organize},
		{"batch apply, rename withheld", BatchApplyCachedDefID, `{"book_ids":["b1"],"rename":false}`, nil},
		{"batch apply, rename allowed", BatchApplyCachedDefID, `{"book_ids":["b1"],"rename":true}`, organize},
		{"batch apply Rename spelling", BatchApplyCachedDefID, `{"Rename":true}`, organize},
		{"batch apply RENAME withheld spelling", BatchApplyCachedDefID, `{"RENAME":false}`, nil},
		{"batch apply unreadable params", BatchApplyCachedDefID, `{"rename":"yes"}`, organize},
		// a queued apply kind
		{"queued apply, rename unset", ApplyWhenScannedDefID, `{"kind":"apply-candidate","book_id":"b1"}`, organize},
		{"queued apply native kind, rename unset", ApplyWhenScannedNativeKind, `{"kind":"apply-candidate","book_id":"b1"}`, organize},
		{"queued apply, rename withheld", ApplyWhenScannedDefID, `{"kind":"apply-candidate","book_id":"b1","rename":false}`, nil},
		{"queued apply, rename allowed", ApplyWhenScannedDefID, `{"kind":"apply-candidate","book_id":"b1","rename":true}`, organize},
		{"queued op-result apply, rename unset", ApplyWhenScannedDefID, `{"kind":"op-result-candidate","book_id":"b1","operation_id":"op1"}`, organize},
		{"queued op-result apply, rename withheld", ApplyWhenScannedDefID, `{"kind":"op-result-candidate","book_id":"b1","rename":false}`, nil},
		{"queued Kind spelling", ApplyWhenScannedDefID, `{"KIND":"apply-candidate","book_id":"b1"}`, organize},
		// the kinds that do not reach the apply pipeline are not apply renames
		{"queued write-back follows its own flag", ApplyWhenScannedDefID, `{"kind":"write-back","book_id":"b1"}`, nil},
		{"queued fetch", ApplyWhenScannedDefID, `{"kind":"fetch","book_id":"b1"}`, nil},
	}
	for _, policy := range []bool{true, false} {
		for _, tc := range cases {
			t.Run(fmt.Sprintf("policy=%v/%s", policy, tc.name), func(t *testing.T) {
				orig := config.Snapshot()
				t.Cleanup(func() { config.ReplaceForTest(orig) })
				config.SetForTest(func(c *config.Config) { c.AutoRenameOnApply = policy })
				got := FileMoveStartPermissions(tc.defID, []byte(tc.params))
				if len(got) != len(tc.want) || (len(got) == 1 && got[0] != tc.want[0]) {
					t.Fatalf("FileMoveStartPermissions(%q, %s) with policy %v = %v, want %v", tc.defID, tc.params, policy, got, tc.want)
				}
			})
		}
	}
}

func ptr[T any](v T) *T { return &v }

// A security review's probes, as stored params. Each holds two keys that differ
// only in case: encoding/json reads the later one as sent, and the other one
// once a map has sorted the object (the registry's checkpoint merge on a
// resume). Whichever way a single reader decides, another
// decides the opposite, so the rule treats every one of them as asking for the
// move.
func TestFileMoveStartPermissions_CaseVariantKeysAskForTheMove(t *testing.T) {
	organize := []auth.Permission{auth.PermLibraryOrganize}
	for _, tc := range []struct {
		name   string
		defID  string
		params string
	}{
		// 1. the kind is read two ways, so the apply kind's rename rule is skipped
		{"apply-when-scanned kind twice", ApplyWhenScannedDefID, `{"kind":"apply-candidate","KIND":"write-back","book_id":"b1","rename":false}`},
		{"apply-when-scanned kind twice, native kind", ApplyWhenScannedNativeKind, `{"KIND":"write-back","kind":"apply-candidate","book_id":"b1","rename":false}`},
		// 2. the decision is read two ways: tags only as sent, a rename once resorted
		{"apply-when-scanned rename twice", ApplyWhenScannedDefID, `{"kind":"write-back","rename":true,"RENAME":false}`},
		{"apply-when-scanned rename twice, false last", ApplyWhenScannedDefID, `{"kind":"apply-candidate","RENAME":true,"rename":false}`},
		// 3. the batch apply's decision, flipped by the resume merge
		{"batch apply rename twice", BatchApplyCachedDefID, `{"book_ids":["b1"],"rename":true,"RENAME":false}`},
		{"batch apply rename twice, native kind", BatchApplyCachedNativeKind, `{"book_ids":["b1"],"Rename":false,"rename":false}`},
		{"batch apply identical keys", BatchApplyCachedDefID, `{"book_ids":["b1"],"rename":false,"rename":false}`},
		// the other two moving defs read their flag the same way
		{"batch save organize twice", BatchSaveDefID, `{"book_ids":["b1"],"organize":false,"ORGANIZE":false}`},
		{"bulk write-back rename twice", BulkWriteBackDefID, `{"book_ids":["b1"],"rename":false,"Rename":false}`},
		// a collision nowhere near the decision still means the bytes are not
		// to be trusted to read the same everywhere
		// no decision stated anywhere
		{"batch apply, no rename, ids twice", BatchApplyCachedDefID, `{"book_ids":["b1"],"Book_IDs":["b2"]}`},
		{"batch apply, no rename, nested pair", BatchApplyCachedDefID, `{"book_ids":["b1"],"pins":{"b1":{"hash":"x","HASH":"y"}}}`},
		{"apply-when-scanned, no rename, kind twice", ApplyWhenScannedDefID, `{"kind":"apply-candidate","KIND":"write-back","book_id":"b1"}`},
		{"nested collision", BatchApplyCachedDefID, `{"book_ids":["b1"],"rename":false,"pins":{"b1":{"hash":"x","HASH":"y"}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := FileMoveStartPermissions(tc.defID, []byte(tc.params))
			if len(got) != 1 || got[0] != organize[0] {
				t.Fatalf("FileMoveStartPermissions(%q, %s) = %v, want %v", tc.defID, tc.params, got, organize)
			}
		})
	}

	// the same keys without a collision are not asked about
	for _, tc := range []struct{ defID, params string }{
		{BatchApplyCachedDefID, `{"book_ids":["b1"],"rename":false,"pins":{"b1":{"hash":"x"}}}`},
		{ApplyWhenScannedDefID, `{"kind":"write-back","rename":false}`},
	} {
		if got := FileMoveStartPermissions(tc.defID, []byte(tc.params)); got != nil {
			t.Errorf("FileMoveStartPermissions(%q, %s) = %v, want nil", tc.defID, tc.params, got)
		}
	}
}

// The registry's automatic resumes ask StoredParamsRefusal before they replay a
// stored run. It governs exactly the definitions FileMoveStartPermissions
// does, refuses a stored case-variant pair at any depth, and gives a reason
// that says what to do.
func TestStoredParamsRefusal(t *testing.T) {
	moving := []string{
		BatchSaveDefID, BatchSaveNativeKind, BulkWriteBackDefID, BulkWriteBackNativeKind,
		BatchApplyCachedDefID, BatchApplyCachedNativeKind, ApplyWhenScannedDefID, ApplyWhenScannedNativeKind,
	}
	colliding := []string{
		`{"book_ids":["b1"],"rename":true,"RENAME":false}`,
		`{"kind":"apply-candidate","KIND":"write-back"}`,
		`{"book_ids":["b1"],"pins":{"b1":{"hash":"x","Hash":"y"}}}`,
	}
	for _, id := range moving {
		if !MovesFiles(id) {
			t.Errorf("MovesFiles(%q) = false", id)
		}
		for _, p := range colliding {
			err := StoredParamsRefusal(id, []byte(p))
			if err == nil {
				t.Errorf("StoredParamsRefusal(%q, %s) = nil, want a refusal", id, p)
				continue
			}
			if !strings.Contains(err.Error(), "params with case-variant duplicate keys; restart it") {
				t.Errorf("reason %q does not say what to do", err)
			}
		}
		for _, p := range []string{``, `null`, `{}`, `{"book_ids":["b1"],"rename":false}`} {
			if err := StoredParamsRefusal(id, []byte(p)); err != nil {
				t.Errorf("StoredParamsRefusal(%q, %s) = %v, want nil", id, p, err)
			}
		}
	}
	// not this package's: a scan with a colliding pair is the registry's to resume
	for _, id := range []string{"library.scan", "library.organize", "nope.missing", ""} {
		if MovesFiles(id) {
			t.Errorf("MovesFiles(%q) = true", id)
		}
		if err := StoredParamsRefusal(id, []byte(colliding[0])); err != nil {
			t.Errorf("StoredParamsRefusal(%q) = %v, want nil", id, err)
		}
	}
}
