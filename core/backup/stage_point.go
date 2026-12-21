// file: core/backup/stage_point.go
// guid: 4f916a10-c760-49a4-b859-432b68f5cd9e

package backup

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/restorejournal"
)

// PointPreview bounds writes after the snapshot by (JournalSeq, CurrentSeq].
type PointPreview struct {
	Point
	CurrentSeq, JournalGap uint64
}

// PreviewRestoreFromPoint reads the current boundary without reserving the point.
func (s *Svc) PreviewRestoreFromPoint(ctx context.Context, name string) (PointPreview, error) {
	var preview PointPreview
	err := s.withPoint(ctx, name, func(c storage.Checkpoint) error {
		preview.Point = pointOf(c)
		return nil
	})
	if err != nil {
		return PointPreview{}, err
	}
	head, err := s.outgoingSeq(ctx)
	if err != nil {
		return PointPreview{}, err
	}
	preview.CurrentSeq = head
	if head > preview.JournalSeq {
		preview.JournalGap = head - preview.JournalSeq
	}
	return preview, nil
}

func (s *Svc) withPoint(ctx context.Context, name string, use func(storage.Checkpoint) error) error {
	if s.o.Store == nil {
		return storage.ErrCheckpointGone
	}
	return s.o.Store.WithRestorePoint(ctx, name, func(c storage.Checkpoint) error {
		src := c.Source
		if src == nil || src.BuildID != s.o.BuildID || src.AppVersion != s.o.AppVersion {
			return fmt.Errorf("%w: restore point requires the binary that created it", ErrBackupTooNew)
		}
		m := &Manifest{App: src.App, PebbleFormat: src.PebbleFormat, Levels: map[string]int{}, Keyspaces: map[string]KSInfo{}}
		for owner, level := range src.Levels {
			m.Levels[string(owner)] = level
		}
		for owner, v := range src.Versions {
			m.Keyspaces[string(owner)] = KSInfo{Version: v}
		}
		if _, err := s.compat(m); err != nil {
			return err
		}
		// Archives allow upgrades and dormant owners. Online points require an exact match.
		supported := storage.Supported(s.o.Owners)
		for owner, have := range supported {
			if level, ok := src.Levels[owner]; !ok || level != have {
				return fmt.Errorf("%w: %s is at level %d, this build serves %d", ErrBackupTooNew, owner, level, have)
			}
		}
		if len(src.Levels) != len(supported) {
			return fmt.Errorf("%w: restore point has different schema owners", ErrBackupTooNew)
		}
		return use(c)
	})
}

func (s *Svc) linkPoint(ctx context.Context, in *restorejournal.Intent, staging string) error {
	return s.withPoint(ctx, in.PointName, func(c storage.Checkpoint) error {
		if dir, err := os.Lstat(c.Dir); err != nil {
			return err
		} else if !dir.IsDir() {
			return storage.ErrCheckpointGone
		}
		in.PointSeq, in.PointAuditHighWater = c.JournalSeq, c.Source.AuditHighWater
		if err := s.o.Disk.linkCheckpoint(ctx, c.Store(), filepath.Join(staging, "db")); err != nil {
			return err
		}
		return syncDir(staging)
	})
}

// linkCheckpoint accepts only real directories and regular files. Never
// follow a symlink or fall back to copying a large store across devices.
func (d Disk) linkCheckpoint(ctx context.Context, src, dst string) error {
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("backup: invalid checkpoint directory")
	}
	if err := os.Mkdir(dst, 0700); err != nil {
		return err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		from, to := filepath.Join(src, e.Name()), filepath.Join(dst, e.Name())
		switch {
		case e.IsDir():
			err = d.linkCheckpoint(ctx, from, to)
		case e.Type().IsRegular():
			err = d.link(from, to)
		default:
			return fmt.Errorf("backup: invalid checkpoint entry %q", e.Name())
		}
		if err != nil {
			return err
		}
	}
	return syncDir(dst)
}
