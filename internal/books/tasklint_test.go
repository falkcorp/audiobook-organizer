// file: internal/books/tasklint_test.go
// guid: 710e9000-635d-4826-8047-68b02275e9ca

package books

import (
	"testing"

	"github.com/falkcorp/mediacore/archtest/tasklint"
)

const (
	aboModule = "github.com/falkcorp/audiobook-organizer"
	// tasklintExempt is the dark-conversion ratchet (05-tasks §5T.8.4): one
	// entry file per conversion row plus F5-18.txt, read as one union.
	tasklintExempt = "testdata/tasklint_exempt.d"
)

// tasklintPackages are books' task packages: every directory that holds an
// entry-file line, plus internal/books/... F5-18 replaces this list with the
// set its Registrar.Tasks call derives.
func tasklintPackages() []string {
	return []string{
		aboModule + "/internal/books/...",
		aboModule + "/internal/maintenance/jobs",
		aboModule + "/internal/plugins/acoustid",
		aboModule + "/internal/plugins/dedup",
		aboModule + "/internal/plugins/deluge",
		aboModule + "/internal/plugins/maintenance",
		aboModule + "/internal/plugins/metafetch",
		aboModule + "/internal/repairs",
		aboModule + "/internal/server",
	}
}

// tasklintOptions is ABO's run. LegacyDefinitions makes HEAD's definition
// forms (v2 OperationDef, the pkg/ops specs) definitions for writer-bypass and
// store-capture, as oplint's probe-v2 did; F5-18 deletes it with HEAD's engine.
// ListFuncs counts books' list functions as registration roots until the flip
// makes ABO's first Registrar.Tasks call (05-tasks §5T.8.2 rule 4).
func tasklintOptions() tasklint.Options {
	return tasklint.Options{
		Packages:      tasklintPackages(),
		ModulePath:    aboModule,
		StorePackages: []string{aboModule + "/internal/books/store"},
		ExemptDir:     tasklintExempt,
		ListFuncs:     true,
		LegacyDefinitions: []string{
			aboModule + "/internal/operations/registry.OperationDef",
			aboModule + "/pkg/ops.TaskSpec",
			aboModule + "/pkg/ops.BatchSpec",
			aboModule + "/pkg/ops.FixerSpec",
		},
	}
}

// TestTasklint_Books: tasklint's six rules over books' task packages pass
// only through the exemption union, and every union line names an existing
// file (05-tasks §5T.8.4).
func TestTasklint_Books(t *testing.T) {
	tasklint.Run(t, tasklintOptions())
}

// TestTasklintExemptions_ShrinkOnly: the entry files may only shrink; an added
// file or line fails (05-tasks §5T.8.4). The base is TASKLINT_SHRINK_BASE in CI
// (the merge queue's base, or the PR merge ref's first parent), else the merge
// base with origin/main (tasklint.CheckShrinkOnly). Without a base it skips
// locally and fails under CI=true. F2-17's own PR is the directory's genesis
// (absent from the base's history, and this call not yet at the base), so it
// passes; a later recreation fails.
func TestTasklintExemptions_ShrinkOnly(t *testing.T) {
	tasklint.CheckShrinkOnly(t, tasklintExempt)
}
