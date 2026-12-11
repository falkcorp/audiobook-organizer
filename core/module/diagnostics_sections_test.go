// file: core/module/diagnostics_sections_test.go
// version: 1.0.0
// guid: 13bd0eff-7c44-473b-9a93-734b2d25fa07
// last-edited: 2026-12-09

package module

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/falkcorp/mediacore/health/diagnostics"
	"github.com/falkcorp/mediacore/rbac"
)

// sectionNames is the Name of each section, in order.
func sectionNames(ss []diagnostics.Section) []string {
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = s.Name
	}
	return out
}

// caseSection is a valid section of the test registrar's module (batcave).
func caseSection(n string) diagnostics.Section {
	return diagnostics.Section{Name: "batcave." + n, Perm: rbac.Need("core:system.manage"),
		Write: func(context.Context, diagnostics.Writer, diagnostics.Viewer) error { return nil }}
}

// Registrar.Diagnostics records the module's sections in call order, across
// calls, and Close hands the kernel a copy.
func TestRegistrar_DiagnosticsRecordedInCallOrder(t *testing.T) {
	r := newTestRegistrar(t)
	r.Diagnostics(caseSection("cases"), caseSection("suits"))
	r.Diagnostics(caseSection("logs"))
	if err := r.Err(); err != nil {
		t.Fatalf("Err = %v", err)
	}
	rec := r.Close()
	if got, want := sectionNames(rec.Diagnostics), []string{"batcave.cases", "batcave.suits", "batcave.logs"}; !slices.Equal(got, want) {
		t.Fatalf("recorded %v, want %v", got, want)
	}
	rec.Diagnostics[0].Name = "mutated"
	if again := r.Close(); again.Diagnostics[0].Name != "batcave.cases" {
		t.Fatalf("Close returned the registrar's own slice: a second Close sees %q", again.Diagnostics[0].Name)
	}
	if rec := newTestRegistrar(t).Close(); len(rec.Diagnostics) != 0 {
		t.Fatalf("a module that never called Diagnostics recorded %v", rec.Diagnostics)
	}
}

// A section Diagnostics refuses is ProblemInvalidRegistration and the whole
// call is dropped (all or none).
func TestRegistrar_DiagnosticsRefusals(t *testing.T) {
	cases := map[string]struct {
		prior []diagnostics.Section
		call  diagnostics.Section
		want  string
	}{
		"name outside":       {call: func() diagnostics.Section { s := caseSection("x"); s.Name = "arkham.x"; return s }(), want: `"batcave."`},
		"bare prefix":        {call: func() diagnostics.Section { s := caseSection("x"); s.Name = "batcave."; return s }(), want: `"batcave."`},
		"bad grammar":        {call: func() diagnostics.Section { s := caseSection("x"); s.Name = "batcave.Two Face"; return s }(), want: `"batcave."`},
		"already registered": {prior: []diagnostics.Section{caseSection("cases")}, call: caseSection("cases"), want: "twice"},
		"twice in one call":  {call: caseSection("sibling"), want: "twice"},
		"no write":           {call: func() diagnostics.Section { s := caseSection("x"); s.Write = nil; return s }(), want: "no Write"},
		"no perm":            {call: func() diagnostics.Section { s := caseSection("x"); s.Perm = rbac.Requirement{}; return s }(), want: "no Perm"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := newTestRegistrar(t)
			if len(tc.prior) > 0 {
				r.Diagnostics(tc.prior...)
			}
			r.Diagnostics(caseSection("sibling"), tc.call)
			err := r.Err()
			if !errors.Is(err, ErrInvalidRegistration) || !strings.Contains(err.Error(), "Diagnostics") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Err = %v, want ErrInvalidRegistration naming Diagnostics and %q", err, tc.want)
			}
			if got := sectionNames(r.Close().Diagnostics); !slices.Equal(got, sectionNames(tc.prior)) {
				t.Fatalf("recorded %v after a refused call, want only the earlier call's %v", got, sectionNames(tc.prior))
			}
		})
	}
}

// After Close the call takes no effect and is reported.
func TestRegistrar_DiagnosticsAfterClose(t *testing.T) {
	var late []Problem
	r := NewRegistrar(RegistrarConfig{Context: t.Context(), Deps: Deps{Module: "batcave"},
		AfterClose: func(p Problem) { late = append(late, p) }})
	r.Close()
	r.Diagnostics(caseSection("late"))
	if len(late) != 1 || late[0].Kind != ProblemRegistrarClosed || !strings.Contains(late[0].Detail, "Diagnostics") {
		t.Fatalf("AfterClose got %v, want one ProblemRegistrarClosed naming Diagnostics", late)
	}
	if rec := r.Close(); len(rec.Diagnostics) != 0 {
		t.Fatalf("a call after Close recorded %v", rec.Diagnostics)
	}
}
