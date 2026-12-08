// file: core/backup/legacy_stamp_zone_test.go
// version: 1.0.0
// guid: 830d2308-e5f3-476e-8527-5a1720e7b2b3
// last-edited: 2026-12-08

package backup_test

import (
	"archive/tar"
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
	_ "time/tzdata" // America/New_York without the machine's zoneinfo

	"github.com/falkcorp/mediacore/backup"
	"github.com/falkcorp/mediacore/internal/backuparchive"
)

// LEGACY-BACKUP-STAMP-ZONE: HEAD names an archive from time.Now() in the host's
// zone, and the catalogue reads that wall clock in Options.Location, letting
// the file's mtime choose when the wall clock means two instants (the fall-back
// repeated hour) or none (the spring-forward gap). These are the plants of
// F3-07's rehearsal line f804a_legacy_stamp_zone (ordering promise #37): the
// reversed-name fall-back pair, a spring-forward pair, a mid-season archive,
// across .tar.gz, .tar.zst and .tar, in a fixed non-UTC zone.

func newYork(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

// stampPlant is one legacy archive: the wall clock HEAD named it with, its
// mtime, and the instant the catalogue must list it at.
type stampPlant struct {
	stamp string
	mtime time.Time
	want  time.Time
}

func utc(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

// plantLegacy writes a one-directory legacy-abo/0 archive (HEAD's layout, no
// manifest) named prefix+stamp+ext, with the given mtime.
func plantLegacy(t *testing.T, e *env, codec string, p stampPlant) string {
	t.Helper()
	c, err := backuparchive.Resolve(codec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(e.backupDir, 0o700); err != nil {
		t.Fatal(err)
	}
	name := e.opts.Prefix + p.stamp + c.Extension()
	path := filepath.Join(e.backupDir, name)
	out, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	cw, err := c.NewWriter(out, 0)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(cw)
	if err := tw.WriteHeader(&tar.Header{Name: "audiobooks.pebble/", Typeflag: tar.TypeDir, Mode: 0o700}); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(tw.Close(), cw.Close(), out.Close()); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, p.mtime, p.mtime); err != nil {
		t.Fatal(err)
	}
	return name
}

func stampEnv(t *testing.T) *env {
	t.Helper()
	e := newEnv(t)
	e.opts.Location = newYork(t)
	e.rebuild()
	return e
}

func TestLegacyStampZone(t *testing.T) {
	cells := []struct {
		name   string
		plants []stampPlant
	}{
		{
			// 01:30 EDT (05:30Z) is named 013000; 01:15 EST, forty-five minutes
			// later (06:15Z), is named 011500. Its name sorts first; it is newer.
			name: "fall-back reversed pair",
			plants: []stampPlant{
				{"20261101_013000", utc("2026-11-01T05:30:04Z"), utc("2026-11-01T05:30:00Z")},
				{"20261101_011500", utc("2026-11-01T06:15:04Z"), utc("2026-11-01T06:15:00Z")},
			},
		},
		{
			// The same pair where the first write ran 40 minutes: its mtime is
			// nearer the EST reading of its name, and the name is still taken
			// before the write, so the EDT reading is the one.
			name: "fall-back reversed pair, slow first write",
			plants: []stampPlant{
				{"20261101_013000", utc("2026-11-01T06:10:00Z"), utc("2026-11-01T05:30:00Z")},
				{"20261101_011500", utc("2026-11-01T06:15:04Z"), utc("2026-11-01T06:15:00Z")},
			},
		},
		{
			// 01:59:30 EST (06:59:30Z) and 03:00:30 EDT (07:00:30Z): one minute
			// apart across the gap, not sixty-one.
			name: "spring-forward pair",
			plants: []stampPlant{
				{"20260308_015930", utc("2026-03-08T06:59:33Z"), utc("2026-03-08T06:59:30Z")},
				{"20260308_030030", utc("2026-03-08T07:00:33Z"), utc("2026-03-08T07:00:30Z")},
			},
		},
		{
			// 02:30 on 2026-03-08 never read on a New York clock. Its readings
			// either side of the gap are 06:30Z (EDT) and 07:30Z (EST); the
			// mtime picks.
			name: "spring-forward nonexistent hour",
			plants: []stampPlant{
				{"20260308_023000", utc("2026-03-08T07:30:05Z"), utc("2026-03-08T07:30:00Z")},
			},
		},
		{
			name: "spring-forward nonexistent hour, early mtime",
			plants: []stampPlant{
				{"20260308_023000", utc("2026-03-08T06:30:05Z"), utc("2026-03-08T06:30:00Z")},
			},
		},
		{
			name: "mid-season",
			plants: []stampPlant{
				{"20260715_120000", utc("2026-07-15T16:00:03Z"), utc("2026-07-15T16:00:00Z")},
				{"20260115_120000", utc("2026-01-15T17:00:03Z"), utc("2026-01-15T17:00:00Z")},
			},
		},
		{
			// A copy reset the mtime to the copy's time. The mtime never
			// replaces the name: a one-reading name keeps it, and a
			// repeated-hour name gets its later reading.
			name: "copied, mtime reset",
			plants: []stampPlant{
				{"20260715_120000", utc("2026-12-01T09:00:00Z"), utc("2026-07-15T16:00:00Z")},
				{"20261101_013000", utc("2026-12-01T09:00:00Z"), utc("2026-11-01T06:30:00Z")},
				{"20260308_023000", utc("2026-12-01T09:00:00Z"), utc("2026-03-08T07:30:00Z")},
			},
		},
		{
			// An mtime set back before every reading: the earliest reading.
			name: "mtime before the name",
			plants: []stampPlant{
				{"20261101_011500", utc("2026-10-01T00:00:00Z"), utc("2026-11-01T05:15:00Z")},
			},
		},
	}
	for _, codec := range []string{"gzip", "zstd", "none"} {
		for _, cell := range cells {
			t.Run(codec+"/"+cell.name, func(t *testing.T) {
				e := stampEnv(t)
				want := map[string]time.Time{}
				for _, p := range cell.plants {
					want[plantLegacy(t, e, codec, p)] = p.want
				}
				list, err := e.svc.List(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				if len(list) != len(cell.plants) {
					t.Fatalf("List = %+v; want %d archives", list, len(cell.plants))
				}
				for _, a := range list {
					if a.Format != backup.FormatLegacyABO {
						t.Errorf("%s: format %q, want legacy", a.Name, a.Format)
					}
					if !a.CreatedAt.Equal(want[a.Name]) {
						t.Errorf("%s: CreatedAt %v, want %v", a.Name, a.CreatedAt, want[a.Name].UTC())
					}
				}
				byWant := slices.Collect(maps.Keys(want))
				slices.SortFunc(byWant, func(a, b string) int { return want[b].Compare(want[a]) })
				var got []string
				for _, a := range list {
					got = append(got, a.Name)
				}
				if !slices.Equal(got, byWant) {
					t.Errorf("List order %v, want newest first %v", got, byWant)
				}
			})
		}
	}
}

// Prune follows the catalogue's order: with room for one archive, the one made
// last stays, though its name sorts first.
func TestLegacyStampZonePruneKeepsTheNewer(t *testing.T) {
	for _, codec := range []string{"gzip", "zstd", "none"} {
		t.Run(codec, func(t *testing.T) {
			e := stampEnv(t)
			plantLegacy(t, e, codec, stampPlant{"20261101_013000", utc("2026-11-01T05:30:04Z"), time.Time{}})
			newer := plantLegacy(t, e, codec, stampPlant{"20261101_011500", utc("2026-11-01T06:15:04Z"), time.Time{}})
			e.settings.MaxCount = 1
			if err := e.svc.Prune(context.Background()); err != nil {
				t.Fatal(err)
			}
			list, err := e.svc.List(context.Background())
			if err != nil || len(list) != 1 || list[0].Name != newer {
				t.Fatalf("after prune List = %+v, %v; want only %s", list, err, newer)
			}
		})
	}
}
