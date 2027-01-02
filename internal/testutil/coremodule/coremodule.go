// file: internal/testutil/coremodule/coremodule.go
// guid: 6cf23262-4101-4cca-9a19-b2877389ed52

// Package coremodule locates the source of the platform core module
// (github.com/falkcorp/mediacore) that this build uses. Core lives in its own
// repository, so a test that reads core's source or its fixtures finds them in
// the module cache, at the version go.mod pins (or in the checkout a replace
// directive names).
package coremodule

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// Path is core's module path.
const Path = "github.com/falkcorp/mediacore"

var dir = sync.OnceValues(func() (string, error) {
	out, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", Path).Output()
	return strings.TrimSpace(string(out)), err
})

// Dir is the directory holding core's source.
func Dir(t testing.TB) string {
	t.Helper()
	d, err := dir()
	if err != nil {
		t.Fatalf("locate %s: %v", Path, err)
	}
	if d == "" {
		t.Fatalf("%s is not in the module cache: run go mod download", Path)
	}
	return d
}

// File is the path of a file of core, named relative to its module root with
// slashes.
func File(t testing.TB, rel string) string {
	t.Helper()
	return filepath.Join(Dir(t), filepath.FromSlash(rel))
}

// Read returns the content of a file of core, named like File.
func Read(t testing.TB, rel string) []byte {
	t.Helper()
	b, err := os.ReadFile(File(t, rel))
	if err != nil {
		t.Fatal(err)
	}
	return b
}
