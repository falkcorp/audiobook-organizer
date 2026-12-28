// file: internal/books/tasklint_test.go
// guid: 710e9000-635d-4826-8047-68b02275e9ca

package books

import (
	"testing"

	"github.com/falkcorp/mediacore/archtest/tasklint"
)

const aboModule = "github.com/falkcorp/audiobook-organizer"

// tasklintPackages are books' task packages: every directory that defines
// or runs a task kind.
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

// tasklintOptions is ABO's run. ListFuncs counts books' list functions as registration roots until the flip
// makes ABO's first Registrar.Tasks call (05-tasks §5T.8.2 rule 4).
func tasklintOptions() tasklint.Options {
	return tasklint.Options{
		Packages:      tasklintPackages(),
		ModulePath:    aboModule,
		StorePackages: []string{aboModule + "/internal/books/store"},
		ListFuncs:     true,
	}
}

// TestTasklint_Books: tasklint's six rules over books' task packages pass
// with no exemption (05-tasks §5T.8.4).
func TestTasklint_Books(t *testing.T) {
	tasklint.Run(t, tasklintOptions())
}
