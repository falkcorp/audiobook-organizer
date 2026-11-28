// file: core/archtest/testsupport_test.go
// version: 1.0.0
// guid: ae98490d-15e6-4dcf-8676-eacf3617d925
// last-edited: 2026-11-28

package archtest

import "testing"

// TestCoreTestSupportRule pins the one predicate the layering guard, the walks
// that skip test code and guards.CoreScopesOnly share (W6 round 2): the roots
// (coretest, archtest, every <pkg>/<pkg>test suite), everything below a root,
// and nothing that only resembles one. tasks/taskstest/parity and
// tasks/taskstest/schedule sit below the taskstest suite, so they are test
// support; tasks/parity, a production sibling, is not.
func TestCoreTestSupportRule(t *testing.T) {
	for rel, want := range map[string]bool{
		"coretest": true, "coretest/crashmatrix": true, "archtest": true, "archtest/guards": true,
		"rbac/rbactest": true, "tasks/taskstest": true, "storage/index/indextest": true,
		"tasks/taskstest/parity": true, "tasks/taskstest/schedule": true, "tasks/taskstest/parity/deeper": true,
		"": false, ".": false, "kernel": false, "tasks": false, "tasks/parity": false, "tasks/engine": false,
		"tasks/taskstesting": false, "coretestx": false, "archtestx/guards": false, "rbac/rbactests": false,
		"testparity": false, "taskstest": false,
	} {
		if got := CoreTestSupport(rel); got != want {
			t.Errorf("CoreTestSupport(%q) = %v, want %v", rel, got, want)
		}
	}
}

// TestLayeringBansProductionImportOfSuiteSubpackages: the layering guard, run
// with CoreTestSupport as its TestSupport, reports a production package that
// imports a package below a conformance suite exactly as it reports one that
// imports the suite itself, and does not layer the sub-packages. Under a
// predicate that stopped at the suite's own directory, tasks/taskstest/parity
// would be an unlayered production package and the import would pass as an
// ordinary edge.
func TestLayeringBansProductionImportOfSuiteSubpackages(t *testing.T) {
	spec := syntheticSpec()
	spec.TestSupport = CoreTestSupport
	for _, imported := range []string{"tasks/taskstest", "tasks/taskstest/parity", "tasks/taskstest/schedule"} {
		g := Graph{Imports: map[string][]string{
			"leaf": {}, "mid": {"leaf", imported}, "top": {"mid"},
			"tasks/taskstest": {"top"}, "tasks/taskstest/parity": {"top"}, "tasks/taskstest/schedule": {"top", "tasks/taskstest"},
		}}
		p := CheckGraph(spec, g)
		if want := "mid imports test-support package " + imported; !hasProblem(p, want) {
			t.Errorf("a production import of %s is not reported (want %q): %v", imported, want, p)
		}
		if hasProblem(p, "has no entry in layerOf") {
			t.Errorf("a suite package was asked for a layer: %v", p)
		}
	}
	clean := Graph{Imports: map[string][]string{
		"leaf": {}, "mid": {"leaf"}, "top": {"mid"},
		"tasks/taskstest": {"top"}, "tasks/taskstest/parity": {"top", "tasks/taskstest"}, "tasks/taskstest/schedule": {"top"},
	}}
	if p := CheckGraph(spec, clean); len(p) != 0 {
		t.Errorf("suite packages importing production code and each other reported problems: %v", p)
	}
}
