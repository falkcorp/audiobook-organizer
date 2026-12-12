// file: internal/libroot/libroot_test.go
// guid: 381c48bd-151c-4949-8a90-515c78aec6cd

package libroot

import (
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/config"
)

func TestDirFallsBackToConfig(t *testing.T) {
	prev := config.Snapshot().RootDir
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { c.RootDir = prev }) })

	config.SetForTest(func(c *config.Config) { c.RootDir = "/tmp/gotham-library" })
	if got := Dir(); got != "/tmp/gotham-library" {
		t.Fatalf("Dir() = %q, want the config root /tmp/gotham-library", got)
	}
}

func TestInstallOverridesAndRestores(t *testing.T) {
	prev := config.Snapshot().RootDir
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { c.RootDir = prev }) })
	config.SetForTest(func(c *config.Config) { c.RootDir = "/tmp/from-config" })

	restore := Install(func() string { return "/tmp/from-roots" })
	if got := Dir(); got != "/tmp/from-roots" {
		t.Fatalf("Dir() after Install = %q, want /tmp/from-roots", got)
	}
	restore()
	if got := Dir(); got != "/tmp/from-config" {
		t.Fatalf("Dir() after restore = %q, want the config fallback /tmp/from-config", got)
	}

	restoreNil := Install(nil)
	if got := Dir(); got != "/tmp/from-config" {
		t.Fatalf("Dir() after Install(nil) = %q, want the config fallback", got)
	}
	restoreNil()
}

func TestSetForTestRestoresOnCleanup(t *testing.T) {
	prev := config.Snapshot().RootDir
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { c.RootDir = prev }) })
	config.SetForTest(func(c *config.Config) { c.RootDir = "/tmp/outer" })

	t.Run("inner", func(t *testing.T) {
		SetForTest(t, "/tmp/inner")
		if got := Dir(); got != "/tmp/inner" {
			t.Fatalf("Dir() inside SetForTest = %q, want /tmp/inner", got)
		}
	})
	if got := Dir(); got != "/tmp/outer" {
		t.Fatalf("Dir() after the subtest = %q, want the config fallback /tmp/outer", got)
	}
}
