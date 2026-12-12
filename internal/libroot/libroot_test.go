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

// TestScopedSetterSettlesAPendingBaseline: an earlier test that changed the
// root with the no-cleanup SetDirForTest and restored it the same way leaves
// a baseline pending. A later test's SetForTest must survive its own
// config.ReplaceForTest (RestoreBaselinesForTest): the pending baseline is
// settled before the scoped install, never fired over it. This is the order
// that broke TestOrganizeInPlace_DirectoryMoveUndoRoundTrip after
// TestAudiobookService_RestoreAudiobook_Success.
func TestScopedSetterSettlesAPendingBaseline(t *testing.T) {
	outer := Install(func() string { return "/srv/original" })
	defer outer()
	defer RestoreBaselinesForTest()

	// The earlier test: set and "restore" with the no-cleanup setter.
	SetDirForTest("/lib")
	SetDirForTest("/srv/original")

	t.Run("later", func(t *testing.T) {
		SetForTest(t, "/srv/scoped")
		RestoreBaselinesForTest() // what config.ReplaceForTest runs
		if got := Dir(); got != "/srv/scoped" {
			t.Fatalf("Dir() = %q after RestoreBaselinesForTest, want the test's scoped root", got)
		}
	})
	if got := Dir(); got != "/srv/original" {
		t.Fatalf("Dir() after the scoped test = %q, want the original reader", got)
	}
}
