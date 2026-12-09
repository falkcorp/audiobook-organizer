// file: core/kernel/diagnostics_boot_test.go
// version: 1.0.0
// guid: 45d369a2-34c7-44a1-ba0d-fd8e68431d4e
// last-edited: 2026-12-09

package kernel

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/health/diagnostics"
	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
)

// caveSection is the test module's one diagnostics section.
var caveSection = diagnostics.Section{Name: "alfred.cave", Perm: rbac.Need("core:system.manage"),
	Write: func(_ context.Context, w diagnostics.Writer, _ diagnostics.Viewer) error {
		return w.JSON("cave.json", map[string]string{"vehicle": "Batmobile"})
	}}

// TestDiagnosticsBoot_NativeExporterAndPrune (F8-04a): with the identity boot
// and the tasks switch, core registers core.diagnostics.export over the native
// exporter and core.diagnostics.prune, the exporter writes core's sections and
// then the enabled modules' Registrar.Diagnostics sections, the bundle
// directory is core.diagnostics.dir beside the database, and the app's
// library roots reach the exporter.
func TestDiagnosticsBoot_NativeExporterAndPrune(t *testing.T) {
	h, c := identityHost(t)
	c.TasksBoot = true
	c.Modules = []module.Module{storageMod("alfred", func(r *module.Registrar) error {
		r.Diagnostics(caveSection)
		return nil
	}, seedStep(1, "cave")).with(func(m *module.Manifest) {
		m.Permissions = []rbac.PermissionSpec{{Name: "alfred:signal", Title: "Signal"}}
	})}
	rootsAsked := 0
	c.DiagnosticsRoots = func() []diagnostics.PathRoot {
		rootsAsked++
		return []diagnostics.PathRoot{{Name: "library", Path: "/srv/gotham/library"}}
	}
	k := h.mustBoot(c)

	kinds := registeredKinds(t, k)
	for _, want := range []tasks.Kind{diagnostics.ExportKind, diagnostics.PruneKind} {
		if !slices.Contains(kinds, want) {
			t.Errorf("%s is not registered: %v", want, kinds)
		}
	}
	if k.diag == nil || k.diag.exp == nil || k.diag.dir == nil {
		t.Fatalf("the diagnostics wiring is incomplete: %+v", k.diag)
	}
	if got, want := k.diag.exp.SectionNames(), []string{"core.system", "core.build", "core.health", "alfred.cave"}; !slices.Equal(got, want) {
		t.Errorf("sections = %v, want %v", got, want)
	}
	if rootsAsked != 2 {
		t.Errorf("the library roots were asked %d times, want once for the routes and once for the exporter", rootsAsked)
	}
	// The boot creates nothing (COR10-7): the first export does, 0700.
	dir := filepath.Join(filepath.Dir(h.db), "diagnostics")
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the boot touched core.diagnostics.dir %s: %v", dir, err)
	}
	if _, err := k.diag.dir.Open(); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Open created or found %s: %v", dir, err)
	}
	if _, err := k.diag.dir.Create(); err != nil {
		t.Fatalf("Create %s: %v", dir, err)
	}
	fi, err := os.Stat(dir)
	if err != nil || !fi.IsDir() {
		t.Fatalf("core.diagnostics.dir %s: %v", dir, err)
	}
	if fi.Mode().Perm() != 0o700 {
		t.Errorf("%s has mode %v, want 0700", dir, fi.Mode().Perm())
	}
	if got := k.diag.retention(); got != 24*time.Hour {
		t.Errorf("retention = %v, want the 24h default", got)
	}
}

// TestDiagnosticsBoot_NotWithoutIdentity: a boot without the identity boot
// registers neither kind and opens no directory (the exporter resolves the
// run's actor through auth and rbac).
func TestDiagnosticsBoot_NotWithoutIdentity(t *testing.T) {
	c, _ := taskConfig(t)
	c.TasksBoot = true
	k := mustNew(t, c)
	for _, kind := range registeredKinds(t, k) {
		if kind == diagnostics.ExportKind || kind == diagnostics.PruneKind {
			t.Errorf("%s registered without the identity boot", kind)
		}
	}
	if k.diag != nil {
		t.Errorf("a diagnostics directory was opened without the identity boot")
	}
}

// TestDiagnosticsDir: core.diagnostics.dir resolves against the database's
// parent unless absolute, "diagnostics" when empty.
func TestDiagnosticsDir(t *testing.T) {
	for _, tc := range []struct{ configured, db, want string }{
		{"diagnostics", "/srv/gotham/storage/main.pebble", "/srv/gotham/storage/diagnostics"},
		{"", "/srv/gotham/storage/main.pebble", "/srv/gotham/storage/diagnostics"},
		{"/var/lib/batcave/diag", "/srv/gotham/storage/main.pebble", "/var/lib/batcave/diag"},
		{"diag", "", "diag"},
	} {
		if got := diagnosticsDir(tc.configured, tc.db); got != tc.want {
			t.Errorf("diagnosticsDir(%q, %q) = %q, want %q", tc.configured, tc.db, got, tc.want)
		}
	}
}
