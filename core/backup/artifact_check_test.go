// file: core/backup/artifact_check_test.go
// version: 1.0.0
// guid: 9413366e-86fb-4450-a66b-b3926172b965
// last-edited: 2026-12-08

package backup_test

import (
	"context"
	"strings"
	"testing"

	"github.com/falkcorp/mediacore/backup"
)

// CheckArtifact accepts each well-formed shape and names what is wrong with
// each malformed one.
func TestCheckArtifact(t *testing.T) {
	snap := func(context.Context, backup.ArtifactWriter) error { return nil }
	restore := func(context.Context, backup.ArtifactReader, string) error { return nil }
	ok := backup.Artifact{Name: "books.playlists", Owner: "books", Class: backup.SystemOfRecord, Consistency: backup.AppendOnly, Dir: "/var/lib/abo/playlists"}
	for name, a := range map[string]backup.Artifact{
		"dir, system of record": ok,
		"hooks":                 {Name: "books.marks", Owner: "books", Class: backup.SystemOfRecord, Consistency: backup.DescribedByStorage, Snapshot: snap, Restore: restore},
		"snapshot only":         {Name: "books.marks", Owner: "books", Class: backup.Derived, Snapshot: snap},
		"secret":                {Name: "core.keyring", Owner: "core/secrets", Class: backup.Secret, Dir: "/etc/keys"},
		"cache":                 {Name: "books.covers", Owner: "books", Class: backup.Cache, Dir: "/var/cache/covers"},
		"recreatable":           {Name: "books.thumbs", Owner: "books", Class: backup.Recreatable, Dir: "/var/cache/thumbs"},
	} {
		if err := backup.CheckArtifact(a); err != nil {
			t.Errorf("%s: CheckArtifact = %v, want nil", name, err)
		}
	}
	bad := func(mut func(*backup.Artifact)) backup.Artifact { a := ok; mut(&a); return a }
	for name, tc := range map[string]struct {
		a    backup.Artifact
		want string
	}{
		"empty name":               {bad(func(a *backup.Artifact) { a.Name = "" }), "confined"},
		"dot-dot name":             {bad(func(a *backup.Artifact) { a.Name = "books..x" }), "confined"},
		"slash in name":            {bad(func(a *backup.Artifact) { a.Name = "books/x" }), "slash"},
		"backslash in name":        {bad(func(a *backup.Artifact) { a.Name = `books\x` }), "confined"},
		"empty owner":              {bad(func(a *backup.Artifact) { a.Owner = "" }), "confined"},
		"no class":                 {bad(func(a *backup.Artifact) { a.Class = backup.ClassInvalid }), "no valid class"},
		"class out of range":       {bad(func(a *backup.Artifact) { a.Class = backup.Recreatable + 1 }), "no valid class"},
		"sor, no consistency":      {bad(func(a *backup.Artifact) { a.Consistency = backup.ConsistencyInvalid }), "must state its consistency"},
		"consistency out of range": {bad(func(a *backup.Artifact) { a.Consistency = backup.AppendOnly + 1 }), "no valid consistency"},
		"no source":                {bad(func(a *backup.Artifact) { a.Dir = "" }), "neither"},
		"two sources":              {bad(func(a *backup.Artifact) { a.Snapshot = snap }), "both"},
		"relative dir":             {bad(func(a *backup.Artifact) { a.Dir = "playlists" }), "not absolute"},
		"restore with dir":         {bad(func(a *backup.Artifact) { a.Restore = restore }), "Restore hook without a Snapshot"},
	} {
		err := backup.CheckArtifact(tc.a)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: CheckArtifact = %v, want an error naming %q", name, err, tc.want)
		}
	}
}
