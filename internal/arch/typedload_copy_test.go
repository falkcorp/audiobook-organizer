// file: internal/arch/typedload_copy_test.go
// guid: 3b9d6e14-7a52-4c08-8f31-e5a0c2d47b69

package arch

import (
	"os"
	"strings"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/testutil/coremodule"
)

// TestTypedloadCopyMatches: tools/fixerstores is a module of its own, so it
// carries a copy of the core module's archtest/typedload (the serial type-checking loader
// every typed packages.Load goes through; see its doc for golang/go#81122).
// From the package clause on, the copy is byte for byte the original: a fix is
// made in core first, and this fails until the copy follows the pinned version.
func TestTypedloadCopyMatches(t *testing.T) {
	orig := coremodule.File(t, "archtest/typedload/load.go")
	const dup = "../../tools/fixerstores/typedload/load.go"
	body := func(path string) string {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		s := string(b)
		i := strings.Index(s, "\npackage typedload\n")
		if i < 0 {
			t.Fatalf("%s has no package typedload clause", path)
		}
		return s[i:]
	}
	if body(orig) != body(dup) {
		t.Errorf("%s differs from %s after the package clause; copy the original", dup, orig)
	}
}
