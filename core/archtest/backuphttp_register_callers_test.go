// file: core/archtest/backuphttp_register_callers_test.go
// version: 1.0.0
// guid: 68efc5b3-c718-43ff-a8be-ac589c8c51ee
// last-edited: 2026-11-29

package archtest

import (
	"maps"
	"strings"
	"testing"
)

// backuphttpTree is a fixture core module: backuphttp declaring Register and
// Deps, a plain package, and a test file that mounts with an empty Deps. extra
// adds or replaces files.
func backuphttpTree(t *testing.T, extra map[string]string) string {
	t.Helper()
	files := map[string]string{
		"go.mod": "module github.com/falkcorp/mediacore\n\ngo 1.27.0\n",
		"internal/backuphttp/routes.go": `package backuphttp

// Register and Deps are named in this comment, which is not a use.
type Deps struct {
	OwnerSet              func() bool
	AllowApplyBeforeOwner bool
}

func Register(group any, d Deps) {}
`,
		"gotham/gotham.go": `package gotham

func Signal() string { return "bat" }
`,
		"gotham/gotham_test.go": `package gotham

import (
	"testing"

	"github.com/falkcorp/mediacore/internal/backuphttp"
)

func TestSignal(t *testing.T) { backuphttp.Register(nil, backuphttp.Deps{}) }
`,
	}
	maps.Copy(files, extra)
	return writeModule(t, files)
}

const backuphttpImport = "import \"github.com/falkcorp/mediacore/internal/backuphttp\"\n\n"

// TestArchtest_BackuphttpRegisterCallers pins the mount obligation of
// backuphttp.Register (F8-04): a non-test mount must pass a non-nil OwnerSet in
// its Deps literal or set AllowApplyBeforeOwner: true. Today there are no
// callers, so the real-core cell passes without looking at one; the fixture
// cells prove the check parses callers and fails a mount that decides nothing.
func TestArchtest_BackuphttpRegisterCallers(t *testing.T) {
	findings := func(t *testing.T, file, body string) []string {
		t.Helper()
		got, err := BackuphttpRegisterCallerFindings(backuphttpTree(t, map[string]string{file: body}))
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	refused := func(t *testing.T, body string) {
		t.Helper()
		got := findings(t, "gotham/mount.go", "package gotham\n\n"+backuphttpImport+body)
		if len(got) == 0 || !strings.Contains(got[0], "gotham/mount.go") {
			t.Errorf("findings = %q, want one naming gotham/mount.go", got)
		}
	}
	allowed := func(t *testing.T, body string) {
		t.Helper()
		if got := findings(t, "gotham/mount.go", "package gotham\n\n"+backuphttpImport+body); len(got) != 0 {
			t.Errorf("findings = %q, want none", got)
		}
	}
	t.Run("NoCallersNoFindings", func(t *testing.T) {
		got, err := BackuphttpRegisterCallerFindings(backuphttpTree(t, nil))
		if err != nil || len(got) != 0 {
			t.Errorf("findings = %q, %v; want none", got, err)
		}
	})
	t.Run("OwnerSetPasses", func(t *testing.T) {
		allowed(t, "func ownerSetOf() bool { return true }\n\nfunc Mount() { backuphttp.Register(nil, backuphttp.Deps{OwnerSet: ownerSetOf}) }\n")
	})
	t.Run("ExplicitOptOutPasses", func(t *testing.T) {
		allowed(t, "func Mount() { backuphttp.Register(nil, backuphttp.Deps{AllowApplyBeforeOwner: true}) }\n")
	})
	t.Run("AliasedImportPasses", func(t *testing.T) {
		got := findings(t, "gotham/mount.go", "package gotham\n\nimport bh \"github.com/falkcorp/mediacore/internal/backuphttp\"\n\nfunc Mount(f func() bool) { bh.Register(nil, bh.Deps{OwnerSet: f}) }\n")
		if len(got) != 0 {
			t.Errorf("findings = %q, want none", got)
		}
	})
	t.Run("EmptyDeps", func(t *testing.T) {
		refused(t, "func Mount() { backuphttp.Register(nil, backuphttp.Deps{}) }\n")
	})
	t.Run("NilOwnerSet", func(t *testing.T) {
		refused(t, "func Mount() { backuphttp.Register(nil, backuphttp.Deps{OwnerSet: nil}) }\n")
	})
	t.Run("OptOutFalse", func(t *testing.T) {
		refused(t, "func Mount() { backuphttp.Register(nil, backuphttp.Deps{AllowApplyBeforeOwner: false}) }\n")
	})
	t.Run("OptOutFromAVariable", func(t *testing.T) {
		refused(t, "func Mount(on bool) { backuphttp.Register(nil, backuphttp.Deps{AllowApplyBeforeOwner: on}) }\n")
	})
	t.Run("PositionalLiteral", func(t *testing.T) {
		refused(t, "func Mount(f func() bool) { backuphttp.Register(nil, backuphttp.Deps{f, false}) }\n")
	})
	t.Run("DepsFromAVariable", func(t *testing.T) {
		refused(t, "func Mount(d backuphttp.Deps) { backuphttp.Register(nil, d) }\n")
	})
	t.Run("DepsFromACall", func(t *testing.T) {
		refused(t, "func deps() backuphttp.Deps { return backuphttp.Deps{OwnerSet: func() bool { return true }} }\n\nfunc Mount() { backuphttp.Register(nil, deps()) }\n")
	})
	t.Run("RegisterAsAValue", func(t *testing.T) {
		refused(t, "var mount = backuphttp.Register\n")
	})
	t.Run("ZeroValueVariable", func(t *testing.T) {
		refused(t, "func Mount() { var d backuphttp.Deps; backuphttp.Register(nil, d) }\n")
	})
	t.Run("DotImport", func(t *testing.T) {
		got := findings(t, "gotham/mount.go", "package gotham\n\nimport . \"github.com/falkcorp/mediacore/internal/backuphttp\"\n\nfunc Mount() { Register(nil, Deps{}) }\n")
		if len(got) == 0 {
			t.Error("a dot-imported mount with an empty Deps passed")
		}
		got = findings(t, "gotham/mount.go", "package gotham\n\nimport . \"github.com/falkcorp/mediacore/internal/backuphttp\"\n\nfunc Mount(f func() bool) { Register(nil, Deps{OwnerSet: f}) }\n")
		if len(got) != 0 {
			t.Errorf("a dot-imported mount with an OwnerSet = %q, want none", got)
		}
	})
	t.Run("Linkname", func(t *testing.T) {
		got := findings(t, "gotham/mount.go", "package gotham\n\nimport _ \"unsafe\"\n\n//go:linkname mount github.com/falkcorp/mediacore/internal/backuphttp.Register\nfunc mount(group any, d any)\n")
		if len(got) != 1 {
			t.Errorf("findings = %q, want exactly one", got)
		}
	})
	t.Run("SiblingOfBackuphttpNotExempt", func(t *testing.T) {
		got := findings(t, "internal/backuphttpx/mount.go", "package backuphttpx\n\n"+backuphttpImport+"func Mount() { backuphttp.Register(nil, backuphttp.Deps{}) }\n")
		if len(got) != 1 || !strings.Contains(got[0], "internal/backuphttpx/mount.go") {
			t.Errorf("findings = %q, want exactly one naming the sibling", got)
		}
	})
	t.Run("TestFilesExempt", func(t *testing.T) {
		// backuphttpTree's own gotham_test.go mounts with an empty Deps.
		got, err := BackuphttpRegisterCallerFindings(backuphttpTree(t, nil))
		if err != nil || len(got) != 0 {
			t.Errorf("findings = %q, %v; want none", got, err)
		}
	})
	t.Run("VacuousTreeRefused", func(t *testing.T) {
		root := writeModule(t, map[string]string{
			"go.mod":           "module github.com/falkcorp/mediacore\n\ngo 1.27.0\n",
			"gotham/gotham.go": "package gotham\n",
		})
		if _, err := BackuphttpRegisterCallerFindings(root); err == nil {
			t.Error("a tree without backuphttp passed")
		}
	})
	t.Run("Core", func(t *testing.T) {
		BackuphttpRegisterCallers(t)
	})
}
