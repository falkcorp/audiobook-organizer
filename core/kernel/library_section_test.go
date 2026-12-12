// file: core/kernel/library_section_test.go
// guid: 1c8d5e27-4a3b-4f69-9e02-b7d6a1c3f845

package kernel

import (
	"strings"
	"testing"

	"github.com/falkcorp/mediacore/config"
	"github.com/falkcorp/mediacore/library"
)

// libraryHandle is the core.library handle of a started config store.
func libraryHandle(t *testing.T, cb *configBoot) *config.Handle[librarySettings] {
	t.Helper()
	for _, x := range cb.handles {
		if h, ok := x.(*config.Handle[librarySettings]); ok {
			return h
		}
	}
	t.Fatal("core.library is not among the core sections")
	return nil
}

// TestCoreLibrarySection_TypedEntries (F7-09 P2): core.library.roots and
// mappings are library.RootSpec and library.Mapping lists. An entry written
// through Apply in its stored JSON form decodes into the typed section (an
// omitted min_free taking library.MinFreeDefault), reaches library through
// librarySource unchanged, and an entry library could never register is
// refused before it is saved: a bad field, two roots of one ID, a mapping with
// no source or a relative remote. A root whose path does not exist is saved
// (the disk is Reload's, which registers it disabled).
func TestCoreLibrarySection_TypedEntries(t *testing.T) {
	cb, _ := startedCfg(t, configIn(t))
	h := libraryHandle(t, cb)
	admin := config.Actor{Subject: "alfred", Interactive: true, Owner: true, Can: func(string) bool { return true }}

	roots := `[{"id":"books-library","path":"/srv/gotham/books","role":"library","owner":"books","min_free":0,"quarantine":".failed","watch":"off"},` +
		`{"id":"import-1","path":"/srv/gotham/does-not-exist","role":"import","owner":"books"}]`
	mappings := `[{"source":"itunes","remote":"C:\\Users\\Bruce\\Music","local":{"root":"books-library","rel":"itunes"},"fold":true}]`
	if err := applyOne(cb, admin, "core.library.roots", roots); err != nil {
		t.Fatalf("Apply roots: %v", err)
	}
	if err := applyOne(cb, admin, "core.library.mappings", mappings); err != nil {
		t.Fatalf("Apply mappings: %v", err)
	}
	got := h.Get()
	if len(got.Roots) != 2 || got.Roots[0].ID != "books-library" || got.Roots[0].Role != library.RoleLibrary ||
		got.Roots[0].MinFree != 0 || got.Roots[0].Watch != library.WatchOff || got.Roots[0].Quarantine != ".failed" {
		t.Fatalf("roots = %+v", got.Roots)
	}
	if got.Roots[1].MinFree != library.MinFreeDefault || got.Roots[1].Role != library.RoleImport {
		t.Errorf("an entry with no min_free = %+v, want MinFreeDefault", got.Roots[1])
	}
	if len(got.Mappings) != 1 || got.Mappings[0].Local != (library.Path{Root: "books-library", Rel: "itunes"}) || !got.Mappings[0].Fold {
		t.Errorf("mappings = %+v", got.Mappings)
	}
	// library reads the entries back through the adapter in the stored form.
	src := librarySource{get: func() librarySettings { return *h.Get() }}
	ks, ok := src.Lookup("core.library.roots")
	if !ok || !strings.Contains(string(ks.Effective), `"id":"import-1"`) || !strings.Contains(string(ks.Effective), `"min_free":-1`) {
		t.Errorf("library reads roots %s (%v)", ks.Effective, ok)
	}

	for name, c := range map[string]struct {
		key  config.Path
		val  string
		want string
	}{
		"a relative root path": {"core.library.roots", `[{"id":"arkham","path":"srv/arkham","role":"import","owner":"books"}]`, "entry 0"},
		"a bad root id":        {"core.library.roots", `[{"id":"Arkham Asylum","path":"/srv/arkham","role":"import","owner":"books"}]`, "not [a-z0-9-]"},
		"an unknown role":      {"core.library.roots", `[{"id":"arkham","path":"/srv/arkham","role":"asylum","owner":"books"}]`, ""},
		"two roots of one id": {"core.library.roots", `[{"id":"arkham","path":"/srv/a","role":"import","owner":"books"},` +
			`{"id":"arkham","path":"/srv/b","role":"import","owner":"books"}]`, "also entry 0"},
		"a mapping with no source": {"core.library.mappings", `[{"source":"","remote":"/dl","local":{"root":"books-library","rel":""}}]`, "source is empty"},
		"a relative remote":        {"core.library.mappings", `[{"source":"itunes","remote":"dl","local":{"root":"books-library","rel":""}}]`, "not an absolute path"},
		"not a mapping":            {"core.library.mappings", `["not a mapping"]`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			before := *h.Get()
			err := applyOne(cb, admin, c.key, c.val)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("Apply = %v, want a refusal containing %q", err, c.want)
			}
			if after := *h.Get(); len(after.Roots) != len(before.Roots) || len(after.Mappings) != len(before.Mappings) {
				t.Errorf("a refused entry changed the section: %+v", after)
			}
		})
	}
	if err := (librarySettings{}).Validate(); err != nil {
		t.Errorf("an empty section = %v", err)
	}
}
