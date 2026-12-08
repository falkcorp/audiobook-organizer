// file: core/kernel/backup_artifacts_test.go
// version: 1.0.0
// guid: 85801f36-35c7-4756-8453-30ceaaeeb1bc
// last-edited: 2026-12-08

package kernel

import (
	"context"
	"slices"
	"testing"

	"github.com/falkcorp/mediacore/backup"
	"github.com/falkcorp/mediacore/module"
)

// TestBackup_ModuleArtifactsAreArchived: an artifact a module declares with
// Registrar.Backup reaches the backup service the boot built
// (backupWireInput's Artifacts), and an archive the service takes carries it
// under artifacts/<owner>/<name>/, with the module's Snapshot hook having run.
func TestBackup_ModuleArtifactsAreArchived(t *testing.T) {
	var snapped int
	robin := mod("robin", func(r *module.Registrar) error {
		r.Backup(backup.Artifact{Name: "robin.notes", Class: backup.SystemOfRecord, Consistency: backup.AppendOnly,
			Snapshot: func(_ context.Context, w backup.ArtifactWriter) error {
				snapped++
				f, err := w.Create("notes.txt", 0o600)
				if err != nil {
					return err
				}
				if _, err := f.Write([]byte("the court of owls")); err != nil {
					return err
				}
				return f.Close()
			}})
		return nil
	})
	f := bootFlipBackup(t, 1, robin)
	if got := f.k.moduleArtifacts(); len(got) != 1 || got[0].Name != "robin.notes" || got[0].Owner != "robin" {
		t.Fatalf("moduleArtifacts = %+v, want robin's one artifact with its owner filled in", got)
	}
	a := f.create(t)
	if snapped != 1 {
		t.Fatalf("the Snapshot hook ran %d times for one archive, want 1", snapped)
	}
	if a.Manifest == nil {
		t.Fatal("the archive has no manifest")
	}
	const want = "artifacts/robin/robin.notes/notes.txt"
	if !slices.ContainsFunc(a.Manifest.Entries, func(e backup.Entry) bool { return e.Path == want && e.Size == int64(len("the court of owls")) }) {
		t.Fatalf("the archive's entries do not carry %s: %+v", want, a.Manifest.Entries)
	}
}
