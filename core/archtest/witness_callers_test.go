// file: core/archtest/witness_callers_test.go
// version: 0.1.0
// guid: 4b7c2e90-1d65-4a38-8f0e-6c9a3d5b7e12
// last-edited: 2026-11-28

package archtest

import (
	"maps"
	"strings"
	"testing"
)

// witnessTree is a fixture core module with the five packages the fence
// names: storage declaring the witness API, the two key owners using the
// constructors, the kernel reading in restore.go, and a plain package. extra
// adds or replaces files, and an empty body removes one.
func witnessTree(t *testing.T, extra map[string]string) string {
	t.Helper()
	files := map[string]string{
		"go.mod": "module github.com/falkcorp/mediacore\n\ngo 1.27.0\n",
		"storage/witness.go": `package storage

type Owner string

type WitnessKey struct {
	owner Owner
	key   []byte
}

// WitnessKeyOf is named in this comment, which is not a use.
func WitnessKeyOf(o Owner, k []byte) WitnessKey { return WitnessKey{owner: o, key: k} }

func WitnessKeyspaceOf(o Owner) WitnessKey { return WitnessKey{owner: o} }

type Opened struct{}

func (o *Opened) ReadWitnesses(ws ...WitnessKey) []int { return make([]int, len(ws)) }

func (o *Opened) WitnessGeneration() (uint64, int) { return 0, 0 }
`,
		"backup/journal/keys.go": `package journal

import "github.com/falkcorp/mediacore/storage"

func RestoreWitnessKeys() (a, b storage.WitnessKey) {
	return storage.WitnessKeyOf("core/backup", []byte("served_boot")), storage.WitnessKeyOf("core/backup", []byte("journal_head"))
}
`,
		"internal/authstore/keys.go": `package authstore

import "github.com/falkcorp/mediacore/storage"

func AccountsWitnessKey() storage.WitnessKey { return storage.WitnessKeyspaceOf("core/auth") }
`,
		"kernel/restore.go": `package kernel

import (
	"github.com/falkcorp/mediacore/backup/journal"
	"github.com/falkcorp/mediacore/storage"
)

func readBoth(o *storage.Opened) {
	a, b := journal.RestoreWitnessKeys()
	_ = o.ReadWitnesses(a, b)
	_, _ = o.WitnessGeneration()
}
`,
		"kernel/other.go": `package kernel

func Signal() string { return "bat" }
`,
		"kernel/restore_test.go": `package kernel

import (
	"testing"

	"github.com/falkcorp/mediacore/storage"
)

func TestHand(t *testing.T) {
	_ = storage.WitnessKeyOf("wayne", nil)
	_ = storage.WitnessKey{}
	var o *storage.Opened
	_ = o.ReadWitnesses()
}
`,
		"gotham/gotham.go": `package gotham

func Signal() string { return "bat" }
`,
	}
	maps.Copy(files, extra)
	for f, body := range files {
		if body == "" {
			delete(files, f)
		}
	}
	return writeModule(t, files)
}

// TestArchtest_WitnessCallers: the owners' constructors, the kernel's reads
// and test files are not reported; every other way to a WitnessKey or a
// witness read is, whatever the import form; the guard refuses a tree that
// lacks a package it names; and real core passes.
func TestArchtest_WitnessCallers(t *testing.T) {
	one := func(t *testing.T, file, body, want string) {
		t.Helper()
		got, err := WitnessCallerFindings(witnessTree(t, map[string]string{file: body}))
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || !strings.Contains(got[0], file) || !strings.Contains(got[0], want) {
			t.Errorf("findings = %q, want exactly one naming %s and %q", got, file, want)
		}
	}
	const imp = "package gotham\n\nimport \"github.com/falkcorp/mediacore/storage\"\n\n"
	t.Run("AllowedNotReported", func(t *testing.T) {
		got, err := WitnessCallerFindings(witnessTree(t, nil))
		if err != nil || len(got) != 0 {
			t.Errorf("findings = %q, %v; want none", got, err)
		}
	})
	t.Run("ConstructorCallInKernel", func(t *testing.T) {
		one(t, "kernel/other.go", "package kernel\n\nimport \"github.com/falkcorp/mediacore/storage\"\n\nvar k = storage.WitnessKeyOf(\"core/auth\", nil)\n", "WitnessKeyOf")
	})
	t.Run("CallInAFileNoTagSetBuilds", func(t *testing.T) {
		// Every tag set but one narrow windows pattern builds for the host
		// OS, so a windows-only file is among IgnoredGoFiles of its package.
		one(t, "gotham/key_windows.go", "//go:build windows\n\npackage gotham\n\nimport \"github.com/falkcorp/mediacore/storage\"\n\nvar k = storage.WitnessKeyOf(\"core/auth\", nil)\n", "WitnessKeyOf")
	})
	t.Run("KeyspaceConstructorElsewhere", func(t *testing.T) {
		one(t, "gotham/key.go", imp+"var k = storage.WitnessKeyspaceOf(\"core/auth\")\n", "WitnessKeyspaceOf")
	})
	t.Run("AliasedImport", func(t *testing.T) {
		one(t, "gotham/key.go", "package gotham\n\nimport st \"github.com/falkcorp/mediacore/storage\"\n\nvar k = st.WitnessKeyOf\n", "WitnessKeyOf")
	})
	t.Run("DotImport", func(t *testing.T) {
		one(t, "gotham/key.go", "package gotham\n\nimport . \"github.com/falkcorp/mediacore/storage\"\n\nvar k = WitnessKeyOf(\"core/auth\", nil)\n", "WitnessKeyOf")
	})
	t.Run("CompositeLiteral", func(t *testing.T) {
		one(t, "gotham/key.go", imp+"var k = storage.WitnessKey{}\n", "composite literal")
	})
	t.Run("CompositeLiteralInAnOwner", func(t *testing.T) {
		one(t, "backup/journal/hand.go", "package journal\n\nimport \"github.com/falkcorp/mediacore/storage\"\n\nvar k = storage.WitnessKey{}\n", "composite literal")
	})
	t.Run("Conversion", func(t *testing.T) {
		one(t, "gotham/key.go", imp+"type fake struct{}\n\nvar k = storage.WitnessKey(fake{})\n", "conversion")
	})
	t.Run("ParenthesisedConversion", func(t *testing.T) {
		one(t, "gotham/key.go", imp+"var k = (storage.WitnessKey)(nil)\n", "conversion")
	})
	t.Run("PointerConversion", func(t *testing.T) {
		one(t, "gotham/key.go", imp+"var k = (*storage.WitnessKey)(nil)\n", "conversion")
	})
	t.Run("TypeDeclaredFromIt", func(t *testing.T) {
		one(t, "gotham/key.go", imp+"type mine storage.WitnessKey\n", "type declared")
	})
	t.Run("ReadWitnessesOutsideRestore", func(t *testing.T) {
		one(t, "kernel/other.go", "package kernel\n\nimport \"github.com/falkcorp/mediacore/storage\"\n\nfunc read(o *storage.Opened) { _ = o.ReadWitnesses() }\n", ".ReadWitnesses")
	})
	t.Run("GenerationOutsideRestore", func(t *testing.T) {
		one(t, "gotham/key.go", imp+"func gen(o *storage.Opened) { _, _ = o.WitnessGeneration() }\n", ".WitnessGeneration")
	})
	t.Run("MethodValue", func(t *testing.T) {
		one(t, "gotham/key.go", imp+"var f = (*storage.Opened).ReadWitnesses\n", ".ReadWitnesses")
	})
	t.Run("RestoreFileOfAnotherPackage", func(t *testing.T) {
		one(t, "gotham/restore.go", imp+"func read(o *storage.Opened) { _ = o.ReadWitnesses() }\n", ".ReadWitnesses")
	})
	t.Run("Linkname", func(t *testing.T) {
		one(t, "gotham/key.go", "package gotham\n\nimport _ \"unsafe\"\n\n//go:linkname read github.com/falkcorp/mediacore/storage.WitnessKeyOf\nfunc read(o any, k []byte) any\n", "linkname")
	})
	t.Run("VacuousTreeRefused", func(t *testing.T) {
		root := writeModule(t, map[string]string{
			"go.mod":           "module github.com/falkcorp/mediacore\n\ngo 1.27.0\n",
			"gotham/gotham.go": "package gotham\n",
		})
		if _, err := WitnessCallerFindings(root); err == nil {
			t.Error("a tree without storage passed")
		}
	})
	t.Run("TreeWithoutStorageRefused", func(t *testing.T) {
		root := writeModule(t, map[string]string{
			"go.mod":                     "module github.com/falkcorp/mediacore\n\ngo 1.27.0\n",
			"kernel/restore.go":          "package kernel\n",
			"backup/journal/keys.go":     "package journal\n",
			"internal/authstore/keys.go": "package authstore\n",
		})
		if _, err := WitnessCallerFindings(root); err == nil {
			t.Error("a tree without storage passed")
		}
	})
	t.Run("TreeWithoutRestoreFileRefused", func(t *testing.T) {
		if _, err := WitnessCallerFindings(witnessTree(t, map[string]string{"kernel/restore.go": ""})); err == nil {
			t.Error("a kernel without restore.go passed: the guard would not know its one reader")
		}
	})
	t.Run("Core", func(t *testing.T) {
		WitnessCallers(t)
	})
}

// rootTree is a fixture root module that requires the fixture core module
// at coreDir, with files laid in it. No package of it is on the allow lists.
func rootTree(t *testing.T, coreDir string, files map[string]string) string {
	t.Helper()
	all := map[string]string{
		"go.mod": "module github.com/falkcorp/audiobook-organizer\n\ngo 1.27.0\n\nrequire github.com/falkcorp/mediacore v0.0.0\n\n" +
			"replace github.com/falkcorp/mediacore => " + coreDir + "\n",
		"internal/books/books.go": "package books\n\nfunc Signal() string { return \"bat\" }\n",
	}
	maps.Copy(all, files)
	return writeModule(t, all)
}

// TestArchtest_WitnessCallersRoot: the root module's packages import core's
// storage too, and none of them may use a witness constructor, reader or
// literal. The guard refuses core itself and a module with no file.
func TestArchtest_WitnessCallersRoot(t *testing.T) {
	const imp = "package books\n\nimport \"github.com/falkcorp/mediacore/storage\"\n\n"
	one := func(t *testing.T, body, want string) {
		t.Helper()
		core := witnessTree(t, nil)
		got, err := WitnessCallerFindingsRoot(rootTree(t, core, map[string]string{"internal/books/witness.go": body}))
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || !strings.Contains(got[0], "witness.go") || !strings.Contains(got[0], want) {
			t.Errorf("findings = %q, want exactly one naming witness.go and %q", got, want)
		}
	}
	t.Run("CleanRootNotReported", func(t *testing.T) {
		got, err := WitnessCallerFindingsRoot(rootTree(t, witnessTree(t, nil), nil))
		if err != nil || len(got) != 0 {
			t.Errorf("findings = %q, %v; want none", got, err)
		}
	})
	t.Run("ConstructorCall", func(t *testing.T) {
		one(t, imp+"var k = storage.WitnessKeyOf(\"core/auth\", nil)\n", "WitnessKeyOf")
	})
	t.Run("CallInAFileNoTagSetBuilds", func(t *testing.T) {
		core := witnessTree(t, nil)
		body := "//go:build windows\n\n" + imp + "var k = storage.WitnessKeyOf(\"core/auth\", nil)\n"
		got, err := WitnessCallerFindingsRoot(rootTree(t, core, map[string]string{"internal/books/witness_windows.go": body}))
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || !strings.Contains(got[0], "witness_windows.go") || !strings.Contains(got[0], "WitnessKeyOf") {
			t.Errorf("findings = %q, want exactly one naming witness_windows.go and WitnessKeyOf", got)
		}
	})
	t.Run("KeyspaceConstructorCall", func(t *testing.T) {
		one(t, imp+"var k = storage.WitnessKeyspaceOf(\"core/auth\")\n", "WitnessKeyspaceOf")
	})
	t.Run("ReadWitnessesCall", func(t *testing.T) {
		one(t, imp+"func read(o *storage.Opened) { _ = o.ReadWitnesses() }\n", ".ReadWitnesses")
	})
	t.Run("WitnessGenerationCall", func(t *testing.T) {
		one(t, imp+"func gen(o *storage.Opened) { _, _ = o.WitnessGeneration() }\n", ".WitnessGeneration")
	})
	t.Run("CompositeLiteral", func(t *testing.T) {
		one(t, imp+"var k = storage.WitnessKey{}\n", "composite literal")
	})
	t.Run("CoreItselfRefused", func(t *testing.T) {
		if _, err := WitnessCallerFindingsRoot(witnessTree(t, nil)); err == nil {
			t.Error("the core module passed as the root module")
		}
	})
	t.Run("ModuleWithNoFileRefused", func(t *testing.T) {
		root := writeModule(t, map[string]string{"go.mod": "module github.com/falkcorp/audiobook-organizer\n\ngo 1.27.0\n"})
		if _, err := WitnessCallerFindingsRoot(root); err == nil {
			t.Error("a module with no Go file passed")
		}
	})
}
