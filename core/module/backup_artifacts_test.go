// file: core/module/backup_artifacts_test.go
// version: 1.0.0
// guid: 16bb2775-1b5a-4db1-917f-227158a70764
// last-edited: 2026-12-08

package module

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/falkcorp/mediacore/backup"
)

// artifactNames is the Name of each artifact, in order.
func artifactNames(as []backup.Artifact) []string {
	out := make([]string, len(as))
	for i, a := range as {
		out[i] = a.Name
	}
	return out
}

// sorArtifact is a valid system-of-record artifact of the test registrar's
// module (batcave) with name batcave.<n>.
func sorArtifact(n string) backup.Artifact {
	return backup.Artifact{Name: "batcave." + n, Class: backup.SystemOfRecord, Consistency: backup.AppendOnly, Dir: "/srv/batcave/" + n}
}

// Registrar.Backup records the module's artifacts in call order, across
// calls, fills in the module's own owner, and Close hands the kernel a copy.
func TestRegistrar_BackupRecordedInCallOrder(t *testing.T) {
	r := newTestRegistrar(t)
	r.Backup(sorArtifact("cases"), sorArtifact("suits"))
	own := sorArtifact("logs")
	own.Owner = "batcave"
	r.Backup(own)
	if err := r.Err(); err != nil {
		t.Fatalf("Err = %v", err)
	}
	rec := r.Close()
	if got, want := artifactNames(rec.Backup), []string{"batcave.cases", "batcave.suits", "batcave.logs"}; !slices.Equal(got, want) {
		t.Fatalf("recorded %v, want %v", got, want)
	}
	for _, a := range rec.Backup {
		if a.Owner != "batcave" {
			t.Fatalf("%s recorded with owner %q, want the module's own", a.Name, a.Owner)
		}
	}
	rec.Backup[0].Name = "mutated"
	if again := r.Close(); again.Backup[0].Name != "batcave.cases" {
		t.Fatalf("Close returned the registrar's own slice: a second Close sees %q", again.Backup[0].Name)
	}
	if rec := newTestRegistrar(t).Close(); len(rec.Backup) != 0 {
		t.Fatalf("a module that never called Backup recorded %v", rec.Backup)
	}
}

// An artifact Backup refuses is ProblemInvalidRegistration and the whole call
// is dropped (all or none): the valid artifact beside the bad one is not
// recorded. A name another call already declared is refused too.
func TestRegistrar_BackupRefusals(t *testing.T) {
	cases := map[string]struct {
		prior []backup.Artifact
		call  backup.Artifact
		want  string
	}{
		"another owner":      {call: func() backup.Artifact { a := sorArtifact("x"); a.Owner = "arkham"; return a }(), want: "its own owner"},
		"name outside":       {call: func() backup.Artifact { a := sorArtifact("x"); a.Name = "arkham.x"; return a }(), want: `"batcave."`},
		"bare prefix":        {call: func() backup.Artifact { a := sorArtifact("x"); a.Name = "batcave."; return a }(), want: `"batcave."`},
		"already registered": {prior: []backup.Artifact{sorArtifact("cases")}, call: sorArtifact("cases"), want: "twice"},
		"twice in one call":  {call: sorArtifact("sibling"), want: "twice"},
		"no consistency":     {call: func() backup.Artifact { a := sorArtifact("x"); a.Consistency = 0; return a }(), want: "consistency"},
		"no source":          {call: func() backup.Artifact { a := sorArtifact("x"); a.Dir = ""; return a }(), want: "neither"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := newTestRegistrar(t)
			if len(tc.prior) > 0 {
				r.Backup(tc.prior...)
			}
			r.Backup(sorArtifact("sibling"), tc.call)
			err := r.Err()
			if !errors.Is(err, ErrInvalidRegistration) || !strings.Contains(err.Error(), "Backup") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Err = %v, want ErrInvalidRegistration naming Backup and %q", err, tc.want)
			}
			if got := artifactNames(r.Close().Backup); !slices.Equal(got, artifactNames(tc.prior)) {
				t.Fatalf("recorded %v after a refused call, want only the earlier call's %v", got, artifactNames(tc.prior))
			}
		})
	}
}

// After Close the call takes no effect and is reported.
func TestRegistrar_BackupAfterClose(t *testing.T) {
	var late []Problem
	r := NewRegistrar(RegistrarConfig{Context: t.Context(), Deps: Deps{Module: "batcave"},
		AfterClose: func(p Problem) { late = append(late, p) }})
	r.Close()
	r.Backup(sorArtifact("late"))
	if len(late) != 1 || late[0].Kind != ProblemRegistrarClosed || !strings.Contains(late[0].Detail, "Backup") {
		t.Fatalf("AfterClose got %v, want one ProblemRegistrarClosed naming Backup", late)
	}
	if rec := r.Close(); len(rec.Backup) != 0 {
		t.Fatalf("a call after Close recorded %v", rec.Backup)
	}
}
