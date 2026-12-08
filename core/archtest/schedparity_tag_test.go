// file: core/archtest/schedparity_tag_test.go
// version: 0.1.0
// guid: 6c2e9b04-d813-4f57-b1a8-30e7c5d9f162
// last-edited: 2026-11-28

package archtest

import (
	"path/filepath"
	"slices"
	"testing"
)

const (
	schedParityTag  = "schedparity"
	schedParityFile = "schedparity_starter.go"
)

// TestScheduleParityTag_InNoReleaseBuild: core/kernel/schedparity_starter.go
// returns the schedule stager (executor.ScheduleStager) the kernel alone may
// mint, for the app's schedule parity test, so it exists only in the build that
// passes -tags schedparity. No other tag set of the one list (default, image,
// darwin, bench, pprof, race, native_taglib, integration, unitlifecycle) carries
// the tag, and under all of them the file is one no tag set builds. The cell
// fails when the file loses its `//go:build schedparity` line (it then compiles
// into every release), and when a tag set other than its own adds the tag.
// goreleaser, the Dockerfiles and the Makefile's build targets are the root
// module's, and internal/arch's TestScheduleParityTag_OnlyTestRunsPassIt reads them.
func TestScheduleParityTag_InNoReleaseBuild(t *testing.T) {
	var others, own []TagSet
	for _, s := range TagSets() {
		if s.Name == schedParityTag {
			if !slices.Equal(s.Tags, []string{schedParityTag}) {
				t.Errorf("the %s set carries tags %v, want exactly [%s]", s.Name, s.Tags, schedParityTag)
			}
			own = append(own, s)
			continue
		}
		if slices.Contains(s.Tags, schedParityTag) {
			t.Errorf("tag set %q carries the %s tag: that build would compile core/kernel/%s, the schedule stager", s.Name, schedParityTag, schedParityFile)
		}
		others = append(others, s)
	}
	if len(own) != 1 {
		t.Fatalf("TagSets lists %d %s sets, want exactly one", len(own), schedParityTag)
	}
	kernel := func(sets []TagSet) *Package {
		t.Helper()
		pkgs, err := Load(LoadOptions{Dir: coreRoot(t), Patterns: []string{"./kernel"}, TagSets: sets})
		if err != nil {
			t.Fatal(err)
		}
		p := pkgs[corePath+"/kernel"]
		if p == nil {
			t.Fatalf("the loader is broken, not the code: core/kernel is missing from %d packages", len(pkgs))
		}
		return p
	}
	has := func(files []string) bool {
		return slices.ContainsFunc(files, func(f string) bool { return filepath.Base(f) == schedParityFile })
	}
	if p := kernel(others); has(p.GoFiles) {
		t.Errorf("core/kernel/%s is built without the %s tag: every release would carry the schedule stager (restore its `//go:build %s` line)", schedParityFile, schedParityTag, schedParityTag)
	} else if !has(p.IgnoredGoFiles) {
		t.Errorf("core/kernel/%s is not in the package at all: the control that proves the cell looks at it is gone", schedParityFile)
	}
	if p := kernel(own); !has(p.GoFiles) {
		t.Errorf("core/kernel/%s is not built under -tags %s: the parity test cannot start through it", schedParityFile, schedParityTag)
	}
}
