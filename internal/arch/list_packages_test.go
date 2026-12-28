// file: internal/arch/list_packages_test.go
// guid: 0e1b1708-ce09-4788-81ca-87130b2af470

package arch

import (
	"bytes"
	"encoding/json"
	"io"
	"os/exec"
	"testing"
)

type listedPackage struct {
	ImportPath, Dir                                    string
	Imports                                            []string
	GoFiles, TestGoFiles, XTestGoFiles, IgnoredGoFiles []string
}

func listPackages(t *testing.T, root string) []listedPackage {
	t.Helper()
	cmd := exec.Command("go", "list", "-json=ImportPath,Dir,Imports,GoFiles,TestGoFiles,XTestGoFiles,IgnoredGoFiles",
		"./...")
	cmd.Dir = root
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("go list: %v\n%s", err, stderr.String())
	}
	var out []listedPackage
	dec := json.NewDecoder(&stdout)
	for {
		var p listedPackage
		if err := dec.Decode(&p); err == io.EOF {
			return out
		} else if err != nil {
			t.Fatalf("decode go list output: %v", err)
		}
		out = append(out, p)
	}
}
