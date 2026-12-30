// file: core/backup/restore_points.go
// guid: 987ab9a3-67f3-4869-9c1f-7cd291cb63a6

package backup

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/falkcorp/mediacore/storage"
)

// ErrRestorePointSpace indicates insufficient headroom for a run snapshot.
var ErrRestorePointSpace = errors.New("backup: insufficient space for a restore point")

// Point describes a local database checkpoint, without exposing filesystem paths.
type Point struct {
	Name, RunID, Reason, Status string
	TakenAt, DeleteAfter        time.Time
	JournalSeq                  uint64
}

// RestorePoints is the module handle for local write-run snapshots.
type RestorePoints interface {
	PreviewRestoreFromPoint(context.Context, string) (PointPreview, error)
	StageRestoreFromPoint(context.Context, string, RestoreOptions) (PendingRestore, error)
	Take(ctx context.Context, runID, reason string) (Point, error)
	Release(ctx context.Context, name string) error
	Pin(ctx context.Context, name string, d time.Duration) error
	List(ctx context.Context) ([]Point, error)
	// ReadPoint reads owner's claims as they were at the point.
	ReadPoint(ctx context.Context, name string, owner storage.Owner, use func(storage.LegacyRange) error) error
}

// RestorePoints keeps the point listing separate from the archive catalogue.
func (s *Svc) RestorePoints() RestorePoints { return pointService{s} }

type pointService struct{ s *Svc }

func (p pointService) PreviewRestoreFromPoint(ctx context.Context, name string) (PointPreview, error) {
	return p.s.PreviewRestoreFromPoint(ctx, name)
}

func (p pointService) StageRestoreFromPoint(ctx context.Context, name string, o RestoreOptions) (PendingRestore, error) {
	return p.s.StageRestoreFromPoint(ctx, name, o)
}

func (p pointService) ReadPoint(ctx context.Context, name string, owner storage.Owner, use func(storage.LegacyRange) error) error {
	return p.s.ReadPoint(ctx, name, owner, use)
}

func (p pointService) Take(ctx context.Context, runID, reason string) (Point, error) {
	s := p.s
	if err := ValidReason(reason); err != nil {
		return Point{}, err
	}
	s.pointsMu.Lock()
	defer s.pointsMu.Unlock()
	if err := ctx.Err(); err != nil {
		return Point{}, err
	}
	n, err := dirSize(s.o.DBPath)
	if err != nil {
		return Point{}, err
	}
	if err := requireRoom(s.o.Disk, uint64(n), s.o.DBPath, uint64(n)); err != nil {
		if errors.Is(err, ErrInsufficientSpace) {
			return Point{}, fmt.Errorf("%w (store %d bytes): %w", ErrRestorePointSpace, n, err)
		}
		return Point{}, err
	}
	b, err := s.o.Markers.Read(ctx)
	if err != nil {
		return Point{}, err
	}
	c, err := s.o.Store.TakeRestorePoint(ctx, runID, reason, b.JournalSeq, storage.PointSource{App: s.o.AppID, AppVersion: s.o.AppVersion, BuildID: s.o.BuildID, AuditHighWater: b.AuditHighWater})
	if err != nil {
		return Point{}, err
	}
	return pointOf(c), nil
}

func (p pointService) Release(ctx context.Context, name string) error {
	return p.s.o.Store.UpdateRestorePoint(ctx, name, 0)
}

func (p pointService) Pin(ctx context.Context, name string, d time.Duration) error {
	if d <= 0 {
		return errors.New("backup: pin duration must be positive")
	}
	return p.s.o.Store.UpdateRestorePoint(ctx, name, d)
}

func (p pointService) List(ctx context.Context) ([]Point, error) {
	all, err := p.s.o.Store.RestorePoints(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Point, 0, len(all))
	for _, c := range all {
		out = append(out, pointOf(c))
	}
	return out, nil
}

func pointOf(c storage.Checkpoint) Point {
	return Point{Name: c.Name, RunID: c.RunID, Reason: c.Reason, Status: c.Status, TakenAt: c.TakenAt, DeleteAfter: *c.DeleteAfter, JournalSeq: c.JournalSeq}
}
