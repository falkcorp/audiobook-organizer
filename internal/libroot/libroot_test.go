// file: internal/libroot/libroot_test.go
// guid: 381c48bd-151c-4949-8a90-515c78aec6cd

package libroot

import "testing"

func TestDirIsEmptyWithNothingInstalled(t *testing.T) {
	restore := Install(nil)
	defer restore()
	if got := Dir(); got != "" {
		t.Fatalf("Dir() with no reader = %q, want \"\" (no settings fallback after F7-09)", got)
	}
}

func TestInstallOverridesAndRestores(t *testing.T) {
	outer := Install(func() string { return "/tmp/outer" })
	defer outer()

	restore := Install(func() string { return "/tmp/from-roots" })
	if got := Dir(); got != "/tmp/from-roots" {
		t.Fatalf("Dir() after Install = %q, want /tmp/from-roots", got)
	}
	restore()
	if got := Dir(); got != "/tmp/outer" {
		t.Fatalf("Dir() after restore = %q, want the previous reader's /tmp/outer", got)
	}
}

func TestSetForTestRestoresOnCleanup(t *testing.T) {
	outer := Install(func() string { return "/tmp/outer" })
	defer outer()
	t.Run("inner", func(t *testing.T) {
		SetForTest(t, "/tmp/inner")
		if got := Dir(); got != "/tmp/inner" {
			t.Fatalf("Dir() inside SetForTest = %q, want /tmp/inner", got)
		}
	})
	if got := Dir(); got != "/tmp/outer" {
		t.Fatalf("Dir() after the subtest = %q, want /tmp/outer", got)
	}
}

func TestProtectedPathsReportInstalled(t *testing.T) {
	restore := InstallProtectedPaths(nil)
	defer restore()
	if p, ok := ProtectedPaths(); ok || p != nil {
		t.Fatalf("ProtectedPaths() with nothing installed = %v, %v; want nil, false", p, ok)
	}
	t.Run("set", func(t *testing.T) {
		SetProtectedPathsForTest(t, "/mnt/itunes")
		p, ok := ProtectedPaths()
		if !ok || len(p) != 1 || p[0] != "/mnt/itunes" {
			t.Fatalf("ProtectedPaths() = %v, %v; want [/mnt/itunes], true", p, ok)
		}
	})
}

func TestMappingsBySource(t *testing.T) {
	SetMappingsForTest(t, SourceDeluge, PathMap{From: "/downloads", To: "/mnt/torrents"})
	if got := Mappings(SourceDeluge); len(got) != 1 || got[0].To != "/mnt/torrents" {
		t.Fatalf("Mappings(deluge) = %v", got)
	}
	if got := Mappings(SourceITunes); got != nil {
		t.Fatalf("Mappings(itunes) = %v, want nil", got)
	}
}
