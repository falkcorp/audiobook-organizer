// file: core/library/entry_validate_test.go
// guid: 6f3e1b2a-8c47-4d95-a0b1-7e2c9d4f5a18

package library

import (
	"errors"
	"testing"
)

// TestRootSpecValidate: the exported check a core.library.roots entry passes
// before it is saved is registration's own field check with the defaults
// applied, and it never looks at the disk.
func TestRootSpecValidate(t *testing.T) {
	good := RootSpec{ID: "books-library", Path: "/srv/gotham/does-not-exist", Role: RoleLibrary, Owner: "books", MinFree: MinFreeDefault}
	if err := good.Validate(); err != nil {
		t.Fatalf("a valid spec whose path does not exist = %v, want nil (the disk is Reload's)", err)
	}
	for name, mod := range map[string]func(*RootSpec){
		"bad id":              func(s *RootSpec) { s.ID = "Books Library" },
		"no role":             func(s *RootSpec) { s.Role = 0 },
		"no owner":            func(s *RootSpec) { s.Owner = "" },
		"relative path":       func(s *RootSpec) { s.Path = "srv/gotham" },
		"negative min_free":   func(s *RootSpec) { s.MinFree = -2 },
		"escaping quarantine": func(s *RootSpec) { s.Quarantine = "../out" },
		"a module's download": func(s *RootSpec) { s.Role = RoleDownload },
		"absolute app dir":    func(s *RootSpec) { s.AppDir = "/etc" },
	} {
		t.Run(name, func(t *testing.T) {
			s := good
			mod(&s)
			if err := s.Validate(); !errors.Is(err, ErrBadRootSpec) {
				t.Errorf("Validate = %v, want ErrBadRootSpec", err)
			}
		})
	}
}

// TestMappingValidate: a mapping entry needs a source, a remote in a form the
// mapper parses (it silently ignores any other), and a valid local Path.
func TestMappingValidate(t *testing.T) {
	local := Path{Root: "books-library", Rel: "incoming"}
	for _, m := range []Mapping{
		{Source: "download:qbit-1", Remote: "/downloads/complete", Local: local},
		{Source: "itunes", Remote: `C:\Users\Bruce\Music`, Local: local, Fold: true},
		{Source: "itunes", Remote: "file://localhost/C:/Users/Bruce/Music", Local: local, Fold: true},
		{Source: "worker:whisper", Remote: `\\gotham-nas\audio`, Local: Path{Root: "books-library"}},
	} {
		if err := m.Validate(); err != nil {
			t.Errorf("%+v = %v, want nil", m, err)
		}
	}
	for name, m := range map[string]Mapping{
		"no source":       {Remote: "/dl", Local: local},
		"no remote":       {Source: "itunes", Local: local},
		"relative remote": {Source: "itunes", Remote: "dl/complete", Local: local},
		"bad local root":  {Source: "itunes", Remote: "/dl", Local: Path{Root: "Bad Root"}},
		"escaping local":  {Source: "itunes", Remote: "/dl", Local: Path{Root: "books-library", Rel: "../x"}},
	} {
		if err := m.Validate(); !errors.Is(err, ErrBadMapping) {
			t.Errorf("%s: Validate = %v, want ErrBadMapping", name, err)
		}
	}
}
