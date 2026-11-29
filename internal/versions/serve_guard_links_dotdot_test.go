// file: internal/versions/serve_guard_links_dotdot_test.go
// version: 1.0.0
// guid: 5a1c8e47-0d2b-4f93-b6e5-7c3a9d1f4e82
// last-edited: 2026-11-29

package versions

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// A link whose text has a ".." after a linked folder reaches what the kernel
// reaches: the ".." is applied after the folder is followed. Joining and
// cleaning the text collapsed "sub/../x" into "x" beside the link, so the guard
// never saw that another book reaches the file and a purge deleted it.

func newTestResolver() *linkResolver { return &linkResolver{dirs: map[string]resolvedDir{}} }

func dotdotLayout(t *testing.T) (real, other, deep, x string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	other = filepath.Join(base, "Arkham Vault")
	deep = filepath.Join(other, "deep")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	x = filepath.Join(other, "hush.m4b")
	writeServed(t, x)
	real = filepath.Join(base, "Gotham")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	return real, other, deep, x
}

func TestLinkResolver_DotDotAfterALinkedFolderIsAppliedWhereTheKernelDoes(t *testing.T) {
	real, _, deep, x := dotdotLayout(t)
	sub := filepath.Join(real, "sub")
	if err := os.Symlink(deep, sub); err != nil {
		t.Fatal(err)
	}
	lexical := filepath.Join(real, "hush.m4b") // what Clean(join) gives

	for name, text := range map[string]string{
		"relative":          "sub/../hush.m4b",
		"absolute":          sub + "/../hush.m4b",
		"relative, doubled": "sub//./../hush.m4b",
	} {
		t.Run(name, func(t *testing.T) {
			link := filepath.Join(real, "L-"+name)
			if err := os.Symlink(text, link); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(link); err != nil {
				t.Fatalf("the kernel cannot open the link: %v", err)
			}
			keys, err := newTestResolver().resolve(link)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(keys, x) {
				t.Errorf("keys %v do not include %s, which the link reaches", keys, x)
			}
			if slices.Contains(keys, lexical) {
				t.Errorf("keys %v include %s, which the link does not reach", keys, lexical)
			}
		})
	}
}

// A nested link (a link to a link with such a text) is followed the same way.
func TestLinkResolver_DotDotInAHopOfAChain(t *testing.T) {
	real, _, deep, x := dotdotLayout(t)
	if err := os.Symlink(deep, filepath.Join(real, "sub")); err != nil {
		t.Fatal(err)
	}
	hop := filepath.Join(real, "hop.m4b")
	if err := os.Symlink("sub/../hush.m4b", hop); err != nil {
		t.Fatal(err)
	}
	outer := filepath.Join(real, "outer.m4b")
	if err := os.Symlink(hop, outer); err != nil {
		t.Fatal(err)
	}
	keys, err := newTestResolver().resolve(outer)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(keys, x) {
		t.Errorf("keys %v do not include %s", keys, x)
	}
}

// A ".." after something the kernel cannot walk through (a missing folder, a
// file) reaches nothing today, and is not an error. The guard fails toward
// protection: it keys the textual reading too, the file a plain join and clean
// would name, when that file exists. The file the kernel cannot reach through
// the link is never keyed.
func TestLinkResolver_DotDotAfterANonFolderKeysTheTextualReading(t *testing.T) {
	real, other, _, x := dotdotLayout(t)
	beside := filepath.Join(real, "hush.m4b")
	writeServed(t, beside)
	dang := filepath.Join(real, "dangling")
	if err := os.Symlink(filepath.Join(other, "nowhere"), dang); err != nil {
		t.Fatal(err)
	}
	lnkToFile := filepath.Join(real, "link-to-file")
	if err := os.Symlink(x, lnkToFile); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{
		"a regular file":     x + "/../hush.m4b",
		"a link to a file":   lnkToFile + "/../hush.m4b",
		"a missing folder":   "nope/../hush.m4b",
		"a dangling link":    "dangling/../hush.m4b",
		"two after a file":   x + "/../../hush.m4b",
		"a name under file":  x + "/name/../hush.m4b",
		"relative, file":     "../Arkham Vault/hush.m4b/../hush.m4b",
		"missing then plain": "nope/also/../hush.m4b",
	} {
		t.Run(name, func(t *testing.T) {
			link := filepath.Join(real, "L-"+name)
			if err := os.Symlink(text, link); err != nil {
				t.Fatal(err)
			}
			keys, err := newTestResolver().resolve(link)
			if err != nil {
				t.Fatalf("a link the kernel cannot open is an error: %v", err)
			}
			collapsed := text
			if !filepath.IsAbs(collapsed) {
				collapsed = filepath.Join(real, collapsed)
			}
			collapsed = filepath.Clean(collapsed)
			want := []string{link}
			if _, err := os.Lstat(collapsed); err == nil {
				want = append(want, collapsed)
			}
			if !slices.Equal(keys, want) {
				t.Errorf("keys = %v, want %v (the link, and the textual reading when it exists)", keys, want)
			}
		})
	}
}

// The textual reading is what a folder created later makes real: a link whose
// text is "nope/../<file>" reaches <file> beside it once "nope" exists. The
// guard keeps the file while it is not yet reachable, so a purge cannot delete
// the file the link would then name.
func TestPurgeKeepsFile_LinkWithDotDotAfterAMissingFolderCannotBeRevivedOntoADeletedFile(t *testing.T) {
	for _, mode := range []string{"nightly-cleanup", "purge-now"} {
		t.Run(mode, func(t *testing.T) {
			f := newServedFixture(t)
			v, slotFile := f.trashedAltWithSlotFile()
			link := filepath.Join(filepath.Dir(slotFile), "hush-link.m4b")
			f.symlink("nope/../"+filepath.Base(slotFile), link)
			f.otherBook("other", link, true, false)

			if mode == "nightly-cleanup" {
				res := f.afterWindow()
				f.requireAllOnDisk(slotFile)
				f.requireKept(res, v, 2) // the file, and the link that sits beside it in the slot
			} else {
				got, _ := f.store.GetBookVersion(v.ID)
				var served *BookServesFilesError
				if err := PurgeVersion(f.store, got, testGuard); !errors.As(err, &served) {
					t.Fatalf("PurgeVersion err = %v, want *BookServesFilesError", err)
				}
				f.requireAllOnDisk(slotFile)
			}
			// The folder shows up later: the link opens the kept file.
			if err := os.Mkdir(filepath.Join(filepath.Dir(slotFile), "nope"), 0o755); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(link); err != nil {
				t.Fatalf("the link does not open the kept file: %v", err)
			}
		})
	}
}

// Controls: a ".." after a plain folder, and a leading "..", still resolve.
func TestLinkResolver_DotDotAfterAPlainFolderStillResolves(t *testing.T) {
	real, _, _, x := dotdotLayout(t)
	for name, text := range map[string]string{
		"leading":       "../Arkham Vault/hush.m4b",
		"after folder":  "../Arkham Vault/deep/../hush.m4b",
		"abs, in-place": filepath.Dir(x) + "/deep/../hush.m4b",
	} {
		link := filepath.Join(real, "L-"+name)
		if err := os.Symlink(text, link); err != nil {
			t.Fatal(err)
		}
		keys, err := newTestResolver().resolve(link)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !slices.Contains(keys, x) {
			t.Errorf("%s: keys %v do not include %s", name, keys, x)
		}
	}
}

// End to end: a purge keeps a file another live book reaches through a link
// with a ".." after a linked folder.
func TestPurgeKeepsFile_AnotherBookLinkReachesItThroughDotDotAfterALinkedFolder(t *testing.T) {
	for name, text := range map[string]func(sub, base string) string{
		"relative": func(sub, base string) string { return "sub/../" + base },
		"absolute": func(sub, base string) string { return sub + "/../" + base },
	} {
		for _, mode := range []string{"nightly-cleanup", "purge-now"} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				f := newServedFixture(t)
				v, slotFile := f.trashedAltWithSlotFile()
				deeper := filepath.Join(filepath.Dir(slotFile), "deeper")
				if err := os.MkdirAll(deeper, 0o755); err != nil {
					t.Fatal(err)
				}
				dir := filepath.Join(t.TempDir(), "Gotham", "Batman Year One")
				sub := filepath.Join(dir, "sub")
				f.symlink(deeper, sub)
				link := filepath.Join(dir, "hush-link.m4b")
				f.symlink(text(sub, filepath.Base(slotFile)), link)
				f.otherBook("other", link, true, false)

				if mode == "nightly-cleanup" {
					res := f.afterWindow()
					f.requireAllOnDisk(slotFile)
					f.requireKept(res, v, 1)
					return
				}
				got, _ := f.store.GetBookVersion(v.ID)
				var served *BookServesFilesError
				if err := PurgeVersion(f.store, got, testGuard); !errors.As(err, &served) {
					t.Fatalf("PurgeVersion err = %v, want *BookServesFilesError", err)
				}
				f.requireAllOnDisk(slotFile)
			})
		}
	}
}
