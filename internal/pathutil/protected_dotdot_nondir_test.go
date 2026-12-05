// file: internal/pathutil/protected_dotdot_nondir_test.go
// version: 1.0.0
// guid: 7d5b4c1e-92a0-4f63-8e1b-3c6a0f9d2b48
// last-edited: 2026-11-29

package pathutil

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// dotdotFixture is a protected folder with a file in it, a plain file (outside
// it), a link to that file, a folder that exists, and a dangling link.
type dotdotFixture struct {
	f      *protectedFixture
	file   string // a regular file in arkham
	lnk    string // a link to file
	folder string // an existing folder in arkham
	dang   string // a dangling link
}

func newDotdotFixture(t *testing.T) *dotdotFixture {
	t.Helper()
	f := newProtectedFixture(t)
	d := &dotdotFixture{f: f}
	d.file = f.unrelated
	d.lnk = filepath.Join(f.arkham, "link-to-file")
	require.NoError(t, os.Symlink(d.file, d.lnk))
	d.folder = filepath.Join(f.arkham, "Existing Folder")
	require.NoError(t, os.MkdirAll(d.folder, 0o755))
	d.dang = filepath.Join(f.arkham, "dangling")
	require.NoError(t, os.Symlink(filepath.Join(f.arkham, "nowhere"), d.dang))
	return d
}

// A ".." that follows something that is not a folder in the target of a dangling
// link is refused: the kernel would not open it, and a place guessed for it is
// a check on a path nothing reaches. Each target is tried as an absolute and a
// relative spelling.
func TestResolveExistingPrefix_DotDotAfterANonFolderFailsClosed(t *testing.T) {
	d := newDotdotFixture(t)
	// Not filepath.Rel: it cleans, which would collapse the ".." under test.
	rel := func(p string) string { return strings.TrimPrefix(p, d.f.arkham+string(filepath.Separator)) }

	shapes := map[string]string{
		"after a regular file":     d.file + "/../x.m4b",
		"after a link to a file":   d.lnk + "/../x.m4b",
		"two after a file":         d.file + "/../../x.m4b",
		"after a name under file":  d.file + "/name/../x.m4b",
		"after a missing":          filepath.Join(d.f.arkham, "nope") + "/../x.m4b",
		"after a dangling link":    d.dang + "/../x.m4b",
		"after a missing, two":     filepath.Join(d.f.arkham, "nope") + "/../../x.m4b",
		"a file then a real turn":  d.file + "/../Existing Folder/gone.m4b",
		"a dot between":            d.file + "/./../x.m4b",
		"doubled separators":       d.file + "//../x.m4b",
		"after a file, then a dir": d.file + "/../Existing Folder/../x.m4b",
	}
	for name, target := range shapes {
		for form, tgt := range map[string]string{"absolute": target, "relative": rel(target)} {
			t.Run(name+"/"+form, func(t *testing.T) {
				l := filepath.Join(d.f.arkham, "case.m4b")
				_ = os.Remove(l)
				require.NoError(t, os.Symlink(tgt, l))
				got, err := ResolveExistingPrefix(l)
				require.Error(t, err, "resolved to %q", got)
				assert.Empty(t, got)
				_, perr := UnderProtectedPath(l, []string{d.f.itunes})
				assert.Error(t, perr, "a protected-path check must not read this as unprotected")
			})
		}
	}
}

// A nested link whose target is "file/../<existing folder>" is refused through
// the link in front of it as well.
func TestResolveExistingPrefix_NestedLinkWithDotDotAfterAFileFailsClosed(t *testing.T) {
	d := newDotdotFixture(t)
	inner := filepath.Join(d.f.arkham, "inner.m4b")
	require.NoError(t, os.Symlink(d.file+"/../Existing Folder/gone.m4b", inner))
	outer := filepath.Join(d.f.arkham, "outer.m4b")
	require.NoError(t, os.Symlink(inner, outer))
	viaFolder := filepath.Join(d.f.arkham, "via-folder")
	require.NoError(t, os.Symlink(d.folder, viaFolder))
	outer2 := filepath.Join(d.f.arkham, "outer2.m4b")
	require.NoError(t, os.Symlink(viaFolder+"/gone.m4b", outer2))

	for _, p := range []string{inner, outer} {
		got, err := ResolveExistingPrefix(p)
		require.Error(t, err, "%s resolved to %q", p, got)
		assert.ErrorIs(t, err, syscall.ENOTDIR)
	}
	// Control: a dangling chain that never meets a ".." after a file resolves.
	got, err := ResolveExistingPrefix(outer2)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(mustEval(t, d.folder), "gone.m4b"), got)
}

// The fail-closed ENOTDIR is the walker's own, not a missing-file answer that a
// caller could take for "not there yet": the error names the target.
func TestResolveExistingPrefix_DotDotAfterAFileIsENOTDIR(t *testing.T) {
	d := newDotdotFixture(t)
	for name, target := range map[string]string{"file": d.file + "/../x.m4b", "link": d.lnk + "/../x.m4b"} {
		l := filepath.Join(d.f.arkham, "enotdir-"+name+".m4b")
		require.NoError(t, os.Symlink(target, l))
		_, err := ResolveExistingPrefix(l)
		require.Error(t, err)
		assert.ErrorIs(t, err, syscall.ENOTDIR, name)
	}
}

// A ".." after a component that does not exist is refused as EINVAL, not as the
// resolver's own "no such file" answer: a caller that reads "not there yet" as
// "nothing to protect" would otherwise take this refusal for permission.
func TestResolveExistingPrefix_DotDotAfterAMissingIsEINVALNotNotExist(t *testing.T) {
	d := newDotdotFixture(t)
	l := filepath.Join(d.f.arkham, "missing-then-up.m4b")
	require.NoError(t, os.Symlink(filepath.Join(d.f.arkham, "nope")+"/../x.m4b", l))
	_, err := ResolveExistingPrefix(l)
	require.Error(t, err)
	assert.ErrorIs(t, err, syscall.EINVAL)
	assert.False(t, errors.Is(err, fs.ErrNotExist), "refusal must not read as a missing file: %v", err)
}

// Controls: a ".." after an existing folder, after a link to a folder, and at
// the start of a relative target still resolve, to where the kernel lands.
func TestResolveExistingPrefix_DotDotAfterAFolderStillResolves(t *testing.T) {
	d := newDotdotFixture(t)
	arkham := mustEval(t, d.f.arkham)
	viaFolder := filepath.Join(d.f.arkham, "via-folder")
	require.NoError(t, os.Symlink(d.folder, viaFolder))

	for name, target := range map[string]string{
		"folder":      d.folder + "/../gone.m4b",
		"link folder": viaFolder + "/../gone.m4b",
		"relative":    "Existing Folder/../gone.m4b",
		"leading":     "../Arkham/gone.m4b",
	} {
		l := filepath.Join(d.f.arkham, "ok-"+name+".m4b")
		require.NoError(t, os.Symlink(target, l))
		got, err := ResolveExistingPrefix(l)
		require.NoError(t, err, name)
		assert.Equal(t, filepath.Join(arkham, "gone.m4b"), got, name)
	}
}
