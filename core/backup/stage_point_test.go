// file: core/backup/stage_point_test.go
// guid: 93b60149-1f8b-4313-83dc-3087101514f3

package backup_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/backup"
	"github.com/falkcorp/mediacore/backup/journal"
	"github.com/falkcorp/mediacore/internal/restoreswap"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/restorejournal"
)

func TestRestorePointSwapAndUndo(t *testing.T) {
	ctx := asOwner(t.Context())
	e, sw := swapperEnv(t, nil)
	e.clock = time.Now()
	restarts := 0
	e.opts.Restart = func(context.Context) error { restarts++; return nil }
	e.rebuild()
	points := e.svc.RestorePoints()
	p, err := points.Take(ctx, "write-1", "pre:run")
	if err != nil {
		t.Fatal(err)
	}
	key := []byte("rogue/a")
	if err := e.st.Keyspace(gothamOwner).Set(ctx, key, []byte("later")); err != nil {
		t.Fatal(err)
	}
	e.markers.head = 12
	preview, err := points.PreviewRestoreFromPoint(ctx, p.Name)
	if err != nil || preview.Point != p || preview.CurrentSeq != 12 || preview.JournalGap != 5 {
		t.Fatalf("preview %+v, %v", preview, err)
	}
	pr, err := points.StageRestoreFromPoint(ctx, p.Name, backup.RestoreOptions{Restart: true})
	if err != nil || pr.Kind != journal.KindCheckpoint || restarts != 1 {
		t.Fatalf("stage %+v, restarts %d: %v", pr, restarts, err)
	}
	raw, err := os.ReadFile(restorejournal.PendingPath(e.stateDir))
	if err != nil {
		t.Fatal(err)
	}
	var in restorejournal.Intent
	if err := json.Unmarshal(raw, &in); err != nil {
		t.Fatal(err)
	}
	if in.PointName != p.Name || in.PointSeq != 7 || in.PointAuditHighWater != 11 || in.OutgoingSeq != 12 {
		t.Fatalf("intent %+v", in)
	}
	src := filepath.Join(storage.CheckpointRoot(e.st.Path(), ""), p.Name, "db")
	files, err := os.ReadDir(src)
	if err != nil || len(files) == 0 {
		t.Fatalf("point files %v: %v", files, err)
	}
	for _, f := range files {
		if f.IsDir() {
			continue
		}
		a, err := f.Info()
		if err != nil {
			t.Fatal(err)
		}
		b, err := os.Stat(filepath.Join(in.Staging, "db", f.Name()))
		if err != nil || os.SameFile(a, b) == (f.Name() == "LOCK") {
			t.Fatalf("%s: every file but the lock is linked: %v", f.Name(), err)
		}
	}
	if err := points.Release(ctx, p.Name); err != nil {
		t.Fatal(err)
	}
	boot := func(want string) {
		t.Helper()
		if err := e.st.DB().Close(); err != nil {
			t.Fatal(err)
		}
		out, err := sw.RunP0a(ctx)
		if err != nil || out.Boot != restoreswap.BootRestore {
			t.Fatalf("swap %+v: %v", out, err)
		}
		e.st.Reboot(e.owners...)
		got, err := e.st.Keyspace(gothamOwner).Get(ctx, key)
		if err != nil || string(got) != want {
			t.Fatalf("got %q, want %q: %v", got, want, err)
		}
		if err := sw.Opened(ctx, out.ID); err != nil {
			t.Fatal(err)
		}
		if err := sw.RestoreApplied(ctx, out.ID); err != nil {
			t.Fatal(err)
		}
	}
	boot("arkham-a")
	e.build()
	e.opts.Stager = sw
	e.rebuild()
	if _, err := e.svc.RevertLastRestore(ctx, backup.RestoreOptions{}); err != nil {
		t.Fatal(err)
	}
	boot("later")
}

func TestRestorePointRefusals(t *testing.T) {
	e := newEnv(t)
	ctx := asOwner(t.Context())
	p, err := e.svc.RestorePoints().Take(ctx, "write", "pre:run")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.StageRestoreFromPoint(backup.WithRestoreProof(ctx, backup.RestoreProof{Owner: true}), p.Name, backup.RestoreOptions{}); !errors.Is(err, backup.ErrRestoreNotAuthorized) {
		t.Fatal(err)
	}
	if _, err := e.svc.StageRestoreFromPoint(ctx, "../"+p.Name, backup.RestoreOptions{}); !errors.Is(err, storage.ErrCheckpointGone) {
		t.Fatal(err)
	}
	// A newer build with the same schema levels can still use the point.
	e.opts.BuildID, e.opts.AppVersion = "different", "9.9.9"
	e.rebuild()
	if _, err := e.svc.PreviewRestoreFromPoint(ctx, p.Name); err != nil {
		t.Fatal(err)
	}
	e.opts.BuildID = "build-1"
	e.opts.Owners = append([]storage.OwnerSpec{}, e.owners...)
	e.opts.Owners[1].Spec.Level++
	e.rebuild()
	if _, err := e.svc.StageRestoreFromPoint(ctx, p.Name, backup.RestoreOptions{}); !errors.Is(err, backup.ErrBackupTooNew) {
		t.Fatal(err)
	}
	e.opts.Owners = e.owners
	linkErr := errors.New("link refused")
	e.opts.Disk.Link = func(string, string) error { return linkErr }
	e.rebuild()
	if _, err := e.svc.StageRestoreFromPoint(ctx, p.Name, backup.RestoreOptions{}); !errors.Is(err, linkErr) {
		t.Fatalf("link refusal: %v", err)
	}
	e.opts.Disk.Link = nil
	e.keys.referenced = []string{"unavailable"}
	e.rebuild()
	if _, err := e.svc.StageRestoreFromPoint(ctx, p.Name, backup.RestoreOptions{}); !errors.Is(err, backup.ErrUnreadableSecrets) {
		t.Fatalf("missing key: %v", err)
	}
	if len(e.stager.staged) != 0 {
		t.Fatal("refusal left intent")
	}
}

func TestReadPoint(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	p, err := e.svc.RestorePoints().Take(ctx, "write", "pre:run")
	if err != nil {
		t.Fatal(err)
	}
	read := func(name string, owner storage.Owner) (n int, err error) {
		err = e.svc.RestorePoints().ReadPoint(ctx, name, owner, func(storage.LegacyRange) error { n++; return nil })
		return n, err
	}
	if n, err := read("../"+p.Name, gothamOwner); !errors.Is(err, storage.ErrCheckpointGone) || n != 0 {
		t.Fatalf("a name outside the points: %d, %v", n, err)
	}
	if n, err := read(p.Name, "nobody"); err == nil || n != 0 {
		t.Fatalf("an owner without claims: %d, %v", n, err)
	}
	// The failed read above closed its handle: the point still opens, twice.
	for range 2 {
		if _, err := read(p.Name, gothamOwner); err != nil && !errors.Is(err, storage.ErrInvalidKeyspace) {
			t.Fatal(err)
		}
	}
}
