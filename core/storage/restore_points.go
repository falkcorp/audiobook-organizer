// file: core/storage/restore_points.go
// guid: f02f83fa-2cc2-44c6-9c28-98796115b2fd

package storage

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"time"

	ipebble "github.com/falkcorp/mediacore/internal/pebble"
)

// RestorePointKind distinguishes run snapshots from migration attempts.
// They never own the migration pointer or participate in boot reuse.
const RestorePointKind = "restore_point"
const maxHeldPoints = 5

// RestorePoints returns this installation's active points, newest first.
// Atomic record replacement allows readers to list without the sweep lock.
func (a *Admin) RestorePoints(ctx context.Context) ([]Checkpoint, error) {
	area := a.db.area("")
	return area.points(ctx, a.InstallID())
}

func (a *cpArea) points(ctx context.Context, id string) ([]Checkpoint, error) {
	recs, err := readRecords(a.fs, a.cpDir, a.log)
	if err != nil {
		return nil, err
	}
	var points []Checkpoint
	for _, r := range recs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if r.rec.Kind != RestorePointKind || r.rec.InstallID != id {
			continue
		}
		c := checkpointOf(a.cpDir, r.name, r.rec)
		if c.Restorable() && c.DeleteAfter != nil && a.now.Before(*c.DeleteAfter) {
			points = append(points, c)
		}
	}
	slices.SortStableFunc(points, func(x, y Checkpoint) int { return y.TakenAt.Compare(x.TakenAt) })
	return points, nil
}

// PointSource captures the compatibility and audit boundaries of an online point.
type PointSource struct {
	App, AppVersion, BuildID string
	AuditHighWater           uint64
	Levels                   map[Owner]int
	Versions                 map[Owner]int
	PebbleFormat             uint64
}

// TakeRestorePoint publishes the verified directory before its record, under
// the sweep lock so garbage collection cannot remove the unpublished copy.
func (a *Admin) TakeRestorePoint(ctx context.Context, runID, reason string, seq uint64, online ...PointSource) (Checkpoint, error) {
	if len(online) > 1 {
		return Checkpoint{}, errors.New("storage: multiple restore point sources")
	}
	db := a.db
	st := db.boot
	area := db.area("")
	dir := area.cpDir
	same, err := st.opts.sameDevice(st.opts.Path, existingAncestor(area.fs, dir))
	if err != nil {
		return Checkpoint{}, err
	}
	if !same {
		return Checkpoint{}, ErrCheckpointDevice
	}
	if err := db.mkdirPrivate(dir); err != nil {
		return Checkpoint{}, err
	}
	unlock, ok, err := area.lockWithin(ctx, pruneLockWait)
	if err != nil {
		return Checkpoint{}, err
	}
	defer unlock()
	if !ok {
		return Checkpoint{}, ErrCheckpointGone
	}
	area.now = st.opts.Clock().UTC()
	name := area.now.Format(checkpointStamp) + "-" + newInstallID()[:8]
	final := filepath.Join(dir, name)
	tmp := final + ".tmp"
	for _, p := range []string{tmp, final, final + ".json"} {
		if _, err := area.fs.Stat(p); err == nil {
			return Checkpoint{}, errors.New("storage: restore point name collision")
		} else if !oserrorNotExist(err) {
			return Checkpoint{}, err
		}
	}
	if err := db.mkdirPrivate(tmp); err != nil {
		return Checkpoint{}, err
	}
	if err := a.Checkpoint(ctx, filepath.Join(tmp, "db")); err != nil {
		return Checkpoint{}, err
	}
	if err := ipebble.SyncDir(area.fs, tmp); err != nil {
		return Checkpoint{}, err
	}
	if err := area.fs.Rename(tmp, final); err != nil {
		return Checkpoint{}, err
	}
	if err := ipebble.SyncDir(area.fs, dir); err != nil {
		return Checkpoint{}, err
	}
	del := area.now.Add(48 * time.Hour)
	rec := checkpointRecord{Kind: RestorePointKind, RunID: runID, Reason: reason, Status: "held", TakenAt: area.now, DeleteAfter: &del, JournalSeq: seq,
		InstallID: st.installID, Epoch: st.epoch.Epoch, DirFSID: st.epoch.DirFSID, DirIno: st.epoch.DirIno, FromRelease: st.opts.FromRelease}
	if len(online) == 1 {
		source := online[0]
		v := db.currentVector()
		source.Levels, source.Versions, source.PebbleFormat = v.Levels, v.Versions, v.Format
		rec.Source = &source
	}
	if err := area.writeRecordAt(dir, name, rec); err != nil {
		return Checkpoint{}, err
	}
	recs, err := readRecords(area.fs, dir, area.log)
	if err != nil {
		return Checkpoint{}, err
	}
	if err := area.trimPoints(recs, st.installID, name, nil); err != nil {
		return Checkpoint{}, err
	}
	return checkpointOf(dir, name, rec), nil
}

// trimPoints also runs during sweep to repair a crash after publication.
// Reserve the newest slot explicitly for clocks with coarse resolution.
func (a *cpArea) trimPoints(recs []namedRecord, id, newest string, rep *SweepReport) error {
	slices.SortStableFunc(recs, func(x, y namedRecord) int { return y.rec.TakenAt.Compare(x.rec.TakenAt) })
	slots := maxHeldPoints
	if newest != "" {
		slots--
	}
	for _, r := range recs {
		c := r.rec
		if c.Kind != RestorePointKind || c.InstallID != id || r.name == newest {
			continue
		}
		if c.DeleteAfter != nil && a.now.Before(*c.DeleteAfter) {
			if c.Status != "held" {
				continue
			}
			if slots > 0 {
				slots--
				continue
			}
		} else if c.DeleteAfter == nil {
			continue
		}
		if err := a.deleteCheckpoint(a.cpDir, r, labelSweepDelete); err != nil {
			return err
		}
		if rep != nil {
			rep.Deleted = append(rep.Deleted, r.name)
		}
	}
	return nil
}

// WithRestorePoint keeps release and retention from unlinking files while
// the caller links the selected checkpoint into private staging.
func (a *Admin) WithRestorePoint(ctx context.Context, name string, use func(Checkpoint) error) error {
	area := a.db.area("")
	unlock, ok, err := area.lockWithin(ctx, pruneLockWait)
	if err != nil {
		return err
	}
	defer unlock()
	if !ok {
		return ErrCheckpointGone
	}
	area.now = a.db.boot.opts.Clock().UTC()
	points, err := area.points(ctx, a.InstallID())
	if err != nil {
		return err
	}
	for _, p := range points {
		if p.Name == name {
			return use(p)
		}
	}
	return ErrCheckpointGone
}

// UpdateRestorePoint pins for d from now, or releases immediately for zero.
// Only records selected from the checkpoint area can supply a deletion path.
func (a *Admin) UpdateRestorePoint(ctx context.Context, name string, d time.Duration) error {
	return a.WithRestorePoint(ctx, name, func(p Checkpoint) error {
		area := a.db.area("")
		if d == 0 {
			return area.deleteCheckpoint(area.cpDir, namedRecord{name: p.Name}, labelSweepDelete)
		}
		if d < 0 {
			return errors.New("storage: invalid pin duration")
		}
		return (&Checkpoints{a: area}).update(name, func(r *checkpointRecord) bool {
			until := area.now.Add(d)
			r.Status, r.DeleteAfter = "pinned", &until
			return true
		})
	})
}
