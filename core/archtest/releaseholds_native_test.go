// file: core/archtest/releaseholds_native_test.go
// version: 0.1.0
// guid: 9a3d6e12-4b87-4c05-8f21-d7c1b50e6a39
// last-edited: 2026-11-28

package archtest

import (
	"reflect"
	"testing"
)

func TestReleaseHoldsRefs(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want []string
	}{
		{"the kernel's interim shape", `package k
func f(k *K) {
	if b := k.cfg.Interim.Holds; b != nil {
		defs = append(defs, providerhttp.ReleaseHoldsTask(b))
	}
}`, nil},
		{"a registry handed to the task", `package k
func f(reg *providerhttp.Registry) { defs = append(defs, providerhttp.ReleaseHoldsTask(reg)) }`, []string{"2: uses ReleaseHoldsTask other than ReleaseHoldsTask(b) with b := <x>.Interim.Holds"}},
		{"the interim name bound from elsewhere", `package k
func f(k *K) {
	if b := k.providers; b != nil {
		defs = append(defs, providerhttp.ReleaseHoldsTask(b))
	}
}`, []string{"4: uses ReleaseHoldsTask other than ReleaseHoldsTask(b) with b := <x>.Interim.Holds"}},
		{"a non-identifier argument", `package k
func f(k *K) {
	if b := k.cfg.Interim.Holds; b != nil {
		_ = providerhttp.ReleaseHoldsTask(k.reg)
	}
}`, []string{"4: uses ReleaseHoldsTask other than ReleaseHoldsTask(b) with b := <x>.Interim.Holds"}},
		{"the task as a function value", `package k
var mk = providerhttp.ReleaseHoldsTask`, []string{"2: uses ReleaseHoldsTask other than ReleaseHoldsTask(b) with b := <x>.Interim.Holds"}},
		{"dot-imported call of a registry", `package k
func f(reg *Registry) { _ = ReleaseHoldsTask(reg) }`, []string{"2: uses ReleaseHoldsTask other than ReleaseHoldsTask(b) with b := <x>.Interim.Holds"}},
		{"a call of the native body", `package k
func f(reg *providerhttp.Registry, rc *tasks.RC) { _, _ = reg.ReleaseHolds(rc, p) }`, []string{"2: selects ReleaseHolds"}},
		{"a method value of the native body", `package k
func f(reg *providerhttp.Registry) { run = reg.ReleaseHolds }`, []string{"2: selects ReleaseHolds"}},
		{"declaring a method of that name is not a reference", `package k
func (h interimHolds) ReleaseHolds(rc *tasks.RC, p P) (R, error) { return R{}, nil }`, nil},
		{"an unrelated task", `package k
func f() { _ = providerhttp.PruneHoldsTask(x) }`, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := releaseHoldsRefs("x.go", tc.src)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("refs = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestNativeReleaseHoldsReachable_Files(t *testing.T) {
	tree := func(extra map[string]string) string {
		files := map[string]string{
			"go.mod":                              "module github.com/falkcorp/mediacore\n\ngo 1.27.0\n",
			"integrations/providerhttp/holds.go":  "package providerhttp\n\nfunc ReleaseHoldsTask(b any) any { return b }\n",
			"integrations/providerhttp/native.go": "package providerhttp\n\ntype Registry struct{}\n\nfunc (r *Registry) ReleaseHolds() {}\nfunc wire(r *Registry) { r.ReleaseHolds(); _ = ReleaseHoldsTask(r) }\n",
			"kernel/core_kinds.go":                "package kernel\n\nfunc f(k *K) {\n\tif b := k.cfg.Interim.Holds; b != nil {\n\t\t_ = providerhttp.ReleaseHoldsTask(b)\n\t}\n}\n",
			"kernel/core_kinds_test.go":           "package kernel\n\nfunc g(r *R) { r.ReleaseHolds() }\n",
		}
		for k, v := range extra {
			files[k] = v
		}
		return writeModule(t, files)
	}
	got, err := NativeReleaseHoldsReachable(tree(nil))
	if err != nil || len(got) != 0 {
		t.Fatalf("a tree whose only caller is the interim shape (test files and providerhttp's own files exempt): %v, %v; want none", got, err)
	}
	got, err = NativeReleaseHoldsReachable(tree(map[string]string{
		"kernel/wire.go": "package kernel\n\nfunc h(r *providerhttp.Registry) { _ = providerhttp.ReleaseHoldsTask(r) }\n",
	}))
	want := []string{"kernel/wire.go:3: uses ReleaseHoldsTask other than ReleaseHoldsTask(b) with b := <x>.Interim.Holds"}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("a registry handed to the task: %v, %v; want %v", got, err, want)
	}
	if _, err := NativeReleaseHoldsReachable(writeModule(t, map[string]string{
		"go.mod":                             "module github.com/falkcorp/mediacore\n\ngo 1.27.0\n",
		"integrations/providerhttp/holds.go": "package providerhttp\n",
	})); err == nil {
		t.Fatal("a tree with no file outside providerhttp passed without looking")
	}
}

// TestNativeReleaseHoldsReachableOverCore: nothing in core wires the native
// release-holds body today (the kernel registers the app's interim backend), so
// the F7-09 promise cell in integrations/providerhttp skips; the day this list is
// not empty that cell decides.
func TestNativeReleaseHoldsReachableOverCore(t *testing.T) {
	got, err := NativeReleaseHoldsReachable(coreRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Logf("the native release-holds body is wired: %v", got)
	}
}
