// file: internal/plugins/maintenance/relink_pre_fix_imports_symlink_test.go
// version: 1.0.0
// guid: 28071e7e-6a08-40fb-a5e3-761b92984437
// last-edited: 2026-11-29

package maintenance

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/fileops"
)

// pfrIdentityHash reads the file it hashes, so it goes through
// fileops.ValidateUserPath. A library file that is a link to a file outside the
// allow-list is refused there: the pass logs and skips it, returning "" (the
// row is left for backfill-file-hashes), and never reads the link's target.
func TestPfrIdentityHash_LinkOutsideTheAllowListIsSkippedCleanly(t *testing.T) {
	f := newPreFixFixture(t)

	outsideDir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	outside := filepath.Join(outsideDir, "Joker Origin.m4b")
	require.NoError(t, os.WriteFile(outside, fragFixtureBytes("joker", 300), 0o644))
	if fileops.IsAllowedPath(outside, []database.ImportPath{{Path: f.root}}) {
		t.Skipf("TMPDIR %q is under a default allow-list prefix, so nothing is outside it", outsideDir)
	}

	inside := f.file(t, "library/Batman Year One/01.m4b", 300)
	link := f.path("library/Batman Year One/02.m4b")
	require.NoError(t, os.Symlink(outside, link))
	alias := f.path("library/Batman Year One/03.m4b")
	require.NoError(t, os.Symlink(inside, alias))

	require.NotEmpty(t, pfrIdentityHash(f.s, database.BookFile{ID: "f1", BookID: "b1", FilePath: inside}),
		"a plain library file must still be hashed")
	require.NotEmpty(t, pfrIdentityHash(f.s, database.BookFile{ID: "f3", BookID: "b1", FilePath: alias}),
		"a link that stays inside the allow-list must still be hashed")
	require.Empty(t, pfrIdentityHash(f.s, database.BookFile{ID: "f2", BookID: "b1", FilePath: link}),
		"a link out of the allow-list must be skipped, not hashed")
}
