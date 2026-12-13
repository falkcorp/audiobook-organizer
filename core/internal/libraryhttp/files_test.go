// file: core/internal/libraryhttp/files_test.go
// guid: 1e7d955a-250b-485e-be68-8106ee29c895

package libraryhttp

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/library"
)

// newMarkedRig is newRig with the app's exclusion markers declared.
func newMarkedRig(t *testing.T, markers []string, specs ...library.RootSpec) *rig {
	t.Helper()
	m, dirs := newManager(t, specs...)
	srv, err := New(Deps{Library: m, ExclusionMarkers: markers})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return &rig{t: t, srv: srv, dirs: dirs}
}

func byName(l listingResponse) map[string]dirEntry {
	out := map[string]dirEntry{}
	for _, e := range l.Entries {
		out[e.Name] = e
	}
	return out
}

// TestBrowse_FilesOptIn: files=true lists the regular files beside the
// directories, sorted together, each with its size and modification time;
// without it the listing is directories only, as before.
func TestBrowse_FilesOptIn(t *testing.T) {
	r := newRig(t, rootSpec("books-library", library.RoleLibrary))
	d := r.dirs["books-library"]
	mkdirs(t, d, "Gotham", "Arkham")
	touch(t, d, "batarang.m4b")
	touch(t, d, ".hidden.m4b")
	if err := os.WriteFile(filepath.Join(d, "Gotham", "alfred.m4b"), make([]byte, 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "empty.m4b"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	when := time.Date(2021, 12, 20, 11, 33, 20, 0, time.UTC)
	if err := os.Chtimes(filepath.Join(d, "batarang.m4b"), when, when); err != nil {
		t.Fatal(err)
	}

	if got := names(list(t, r, q("root", "books-library"))); !slices.Equal(got, []string{"Arkham", "Gotham"}) {
		t.Fatalf("without files: names = %v", got)
	}
	l := list(t, r, q("root", "books-library", "files", "true"))
	if got := names(l); !slices.Equal(got, []string{"Arkham", "Gotham", "batarang.m4b", "empty.m4b"}) {
		t.Fatalf("with files: names = %v", got)
	}
	es := byName(l)
	if b := es["batarang.m4b"]; b.IsDir || b.Size == nil || *b.Size != 1 || b.ModTime != when.Unix() || b.Rel != "batarang.m4b" {
		t.Errorf("batarang = %+v", b)
	}
	// A zero-byte file still says its size.
	if e := es["empty.m4b"]; e.Size == nil || *e.Size != 0 {
		t.Errorf("empty = %+v", e)
	}
	if g := es["Gotham"]; !g.IsDir || g.Size != nil || g.ModTime != 0 {
		t.Errorf("a directory carries file fields: %+v", g)
	}
	sub := list(t, r, q("root", "books-library", "rel", "Gotham", "files", "1"))
	if e := byName(sub)["alfred.m4b"]; e.Rel != "Gotham/alfred.m4b" || e.Size == nil || *e.Size != 4096 {
		t.Errorf("alfred = %+v", e)
	}
	// files=false is the default.
	if got := names(list(t, r, q("root", "books-library", "files", "false"))); !slices.Equal(got, []string{"Arkham", "Gotham"}) {
		t.Errorf("files=false: names = %v", got)
	}
}

// TestBrowse_FilesNeverFollowLinksOrShowReserved: a symlink to a file is not a
// file, and the AppDir's files are never listed, whoever asks.
func TestBrowse_FilesNeverFollowLinksOrShowReserved(t *testing.T) {
	r := newRig(t, rootSpec("books-library", library.RoleLibrary))
	d := r.dirs["books-library"]
	touch(t, d, "real.m4b")
	if err := os.Symlink("real.m4b", filepath.Join(d, "link.m4b")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink(filepath.Join(library.DefaultAppDir, "root.json"), filepath.Join(d, "sentinel-link")); err != nil {
		t.Fatal(err)
	}
	if got := names(list(t, r, q("root", "books-library", "files", "true"))); !slices.Equal(got, []string{"real.m4b"}) {
		t.Fatalf("names = %v", got)
	}
	res := r.get(browser, q("root", "books-library", "rel", library.DefaultAppDir, "files", "true"))
	if res.code != 403 || res.problem(t).Code != "library.path_hidden" {
		t.Fatalf("AppDir with files = %d %s", res.code, res.body)
	}
}

func TestBrowse_FilesBadValue_400(t *testing.T) {
	r := newRig(t, rootSpec("books-library", library.RoleLibrary))
	res := r.get(browser, q("root", "books-library", "files", "lots"))
	if res.code != 400 || res.problem(t).Code != "library.invalid_query" {
		t.Fatalf("= %d %s", res.code, res.body)
	}
}

// TestBrowse_FilesStillOperatorOnly: the opt-in is the same route under the
// same requirement.
func TestBrowse_FilesStillOperatorOnly(t *testing.T) {
	r := newRig(t, rootSpec("books-library", library.RoleLibrary))
	touch(t, r.dirs["books-library"], "real.m4b")
	res := r.get(session("robin", scopeBrowse), q("root", "books-library", "files", "true"))
	if res.code != 403 || res.problem(t).Code != "permission_denied" {
		t.Fatalf("= %d %s", res.code, res.body)
	}
	if strings.Contains(string(res.body), "real.m4b") {
		t.Error("a refusal leaked a file name")
	}
}

// TestBrowse_ExclusionMarkers: a directory holding a declared marker is
// excluded: true; the marker itself is a dot file and never listed.
func TestBrowse_ExclusionMarkers(t *testing.T) {
	r := newMarkedRig(t, []string{".jabexclude"}, rootSpec("books-library", library.RoleLibrary))
	d := r.dirs["books-library"]
	mkdirs(t, d, "Gotham", "Arkham", "Arkham/Cells")
	touch(t, d, "Arkham/.jabexclude")
	touch(t, d, "Gotham/.other")
	l := list(t, r, q("root", "books-library", "files", "true"))
	es := byName(l)
	if !es["Arkham"].Excluded || es["Gotham"].Excluded {
		t.Fatalf("entries = %+v", l.Entries)
	}
	sub := list(t, r, q("root", "books-library", "rel", "Arkham", "files", "true"))
	if got := names(sub); !slices.Equal(got, []string{"Cells"}) {
		t.Errorf("the marker is listed: %v", got)
	}
	if strings.Contains(string(r.get(browser, q("root", "books-library")).body), `"name":"Gotham","rel":"Gotham","is_dir":true,"excluded"`) {
		t.Error("excluded is present on an included directory")
	}
	// Without declared markers nothing is marked.
	plain := newRig(t, library.RootSpec{ID: "books-library", Name: "Library", Owner: "books", Role: library.RoleLibrary, Path: d})
	for _, e := range list(t, plain, q("root", "books-library")).Entries {
		if e.Excluded {
			t.Errorf("%s excluded with no markers declared", e.Name)
		}
	}
}

// lstatFault is a RootReader whose Lstat fails with err for the names in bad
// and answers "does not exist" for every other name.
type lstatFault struct {
	library.RootReader
	bad map[string]error
}

func (f lstatFault) Lstat(name string) (fs.FileInfo, error) {
	if err, ok := f.bad[name]; ok {
		return nil, err
	}
	return nil, fs.ErrNotExist
}

// TestDecorate_UncheckableMarkerFailsTheListing: a directory whose marker
// cannot be checked is not shown as included, and a file that vanished between
// the read and its Lstat is dropped.
func TestDecorate_UncheckableMarkerFailsTheListing(t *testing.T) {
	m, _ := newManager(t, rootSpec("books-library", library.RoleLibrary))
	srv, err := New(Deps{Library: m, ExclusionMarkers: []string{".jabexclude"}})
	if err != nil {
		t.Fatal(err)
	}
	fsys := lstatFault{bad: map[string]error{"Arkham/.jabexclude": fs.ErrPermission}}
	entries := []dirEntry{{Name: "Arkham", Rel: "Arkham", IsDir: true}, {Name: "Gotham", Rel: "Gotham", IsDir: true}}
	if _, err := srv.decorate(context.Background(), fsys, entries); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("decorate = %v, want the permission error", err)
	}
	got, err := srv.decorate(context.Background(), lstatFault{}, []dirEntry{
		{Name: "Gotham", Rel: "Gotham", IsDir: true}, {Name: "gone.m4b", Rel: "gone.m4b"},
	})
	if err != nil || len(got) != 1 || got[0].Name != "Gotham" || got[0].Excluded {
		t.Fatalf("decorate = %+v, %v; want Gotham alone, included", got, err)
	}
}

func TestNew_RefusesABadMarker(t *testing.T) {
	m, _ := newManager(t, rootSpec("books-library", library.RoleLibrary))
	for _, bad := range []string{"", ".", "..", "a/b", `a\b`} {
		if _, err := New(Deps{Library: m, ExclusionMarkers: []string{bad}}); !errors.Is(err, errBadMarker) {
			t.Errorf("marker %q: err = %v", bad, err)
		}
	}
}

// TestBrowse_DiskInfo: a listing carries the root's capacity; an external root
// is not writable. The roots listing carries none.
func TestBrowse_DiskInfo(t *testing.T) {
	r := newRig(t, rootSpec("books-library", library.RoleLibrary))
	l := list(t, r, q("root", "books-library"))
	if l.Disk == nil || !l.Disk.Readable || !l.Disk.Writable || l.Disk.TotalBytes == nil || l.Disk.FreeBytes == nil ||
		*l.Disk.TotalBytes == 0 || *l.Disk.FreeBytes > *l.Disk.TotalBytes {
		t.Fatalf("disk = %+v", l.Disk)
	}
	// An external root has no sentinel; an empty one reads as unmounted.
	ext := newRig(t, rootSpec("itunes-wayne", library.RoleExternal))
	mkdirs(t, ext.dirs["itunes-wayne"], "Music")
	if ext := list(t, ext, q("root", "itunes-wayne")); ext.Disk == nil || ext.Disk.Writable || !ext.Disk.Readable {
		t.Errorf("external disk = %+v", ext.Disk)
	}
	if strings.Contains(string(r.get(browser, nil).body), "disk") {
		t.Error("the roots listing carries disk figures")
	}
}
