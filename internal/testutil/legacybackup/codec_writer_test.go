// file: internal/testutil/legacybackup/codec_writer_test.go
// version: 1.0.0
// guid: b84c66c3-0f9e-488d-9985-92cab5de2d65
// last-edited: 2026-12-08

package legacybackup

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/backup"
)

// TestListBackupsSeesEveryFormat is the retention guard.
//
// enforceRetention and the organizer's freshness check both call ListBackups,
// so a listing predicate that recognised only .tar.gz would make zstd archives
// invisible to retention: nothing would ever be pruned and the backup directory
// would grow without bound. That is the 2026-08-29 outage.
func TestListBackupsSeesEveryFormat(t *testing.T) {
	dir := t.TempDir()
	names := []string{
		"audiobooks_pebble_20260829_010203.tar.gz",
		"audiobooks_pebble_20260829_010204.tar.zst",
		"audiobooks_pebble_20260829_010205.tar",
	}
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o600); err != nil {
			t.Fatalf("write %s: %v", n, err)
		}
	}
	// Not an archive; must not be listed, and must never be a retention target.
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("x"), 0o600); err != nil {
		t.Fatalf("write notes: %v", err)
	}

	got, err := ListBackups(dir)
	if err != nil {
		t.Fatalf("ListBackups: %v", err)
	}
	if len(got) != len(names) {
		var listed []string
		for _, b := range got {
			listed = append(listed, b.Filename)
		}
		t.Fatalf("expected %d archives, got %d (%s) -- an unlisted archive is an archive "+
			"retention will never prune", len(names), len(got), strings.Join(listed, ", "))
	}
	for _, b := range got {
		if b.Filename == "notes.txt" {
			t.Fatal("a non-archive was listed as a backup; retention could delete it")
		}
	}
}

// TestCreateBackupHonoursCompression checks the setting reaches the filename
// and the bytes, through the real CreateBackup path.
func TestCreateBackupHonoursCompression(t *testing.T) {
	for _, tc := range []struct {
		compression string
		wantExt     string
	}{
		{backup.CompressionGzip, ".tar.gz"},
		{backup.CompressionZstd, ".tar.zst"},
		{backup.CompressionNone, ".tar"},
		{"", ".tar.gz"}, // unset must stay gzip
	} {
		t.Run("compression="+tc.compression, func(t *testing.T) {
			src := t.TempDir()
			if err := os.WriteFile(filepath.Join(src, "data.dat"),
				bytes.Repeat([]byte("compressible "), 2048), 0o600); err != nil {
				t.Fatalf("seed: %v", err)
			}

			cfg := DefaultBackupConfig()
			cfg.BackupDir = t.TempDir()
			cfg.Compression = tc.compression
			cfg.CompressionLevel = backup.LevelDefault

			info, err := CreateBackup(src, "pebble", cfg)
			if err != nil {
				t.Fatalf("CreateBackup: %v", err)
			}
			if !strings.HasSuffix(info.Filename, tc.wantExt) {
				t.Fatalf("filename %q does not end in %q", info.Filename, tc.wantExt)
			}

			f, err := os.Open(info.Path)
			if err != nil {
				t.Fatalf("open archive: %v", err)
			}
			defer f.Close()
			got := sniffCompression(t, f)
			want := tc.compression
			if want == "" {
				want = backup.CompressionGzip
			}
			if got != want {
				t.Fatalf("archive bytes are %s, config asked for %s", got, want)
			}
		})
	}
}

// TestCreateBackupRejectsUnknownCompressionWithoutLeavingAFile makes sure a
// typo fails cleanly. A zero-byte archive left behind would be listed as a real
// backup and could be restored from.
func TestCreateBackupRejectsUnknownCompressionWithoutLeavingAFile(t *testing.T) {
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "data.dat"), []byte("x"), 0o600); err != nil {
		t.Fatalf("seed: %v", err)
	}
	dest := t.TempDir()

	cfg := DefaultBackupConfig()
	cfg.BackupDir = dest
	cfg.Compression = "lz4"

	if _, err := CreateBackup(src, "pebble", cfg); err == nil {
		t.Fatal("an unknown compression name must fail the backup")
	}
	entries, err := os.ReadDir(dest)
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	for _, e := range entries {
		if hasArchiveExtension(e.Name()) {
			t.Fatalf("a failed backup left an archive behind: %s", e.Name())
		}
	}
}

// TestBadCompressionDoesNotPruneBackups is the regression test for the worst
// defect this feature nearly shipped.
//
// enforceRetention runs before the archive is written, so if the codec is only
// resolved afterwards, a single typo in backup_compression deletes archives on
// every attempt and never writes a replacement. With the byte bound and
// production-sized archives the first attempt alone strips history to the
// one-archive floor -- and the organizer logs it as a warning and proceeds.
func TestBadCompressionDoesNotPruneBackups(t *testing.T) {
	dir := t.TempDir()
	existing := []string{
		"audiobooks_pebble_20260101_000001.tar.gz",
		"audiobooks_pebble_20260102_000002.tar.gz",
		"audiobooks_pebble_20260103_000003.tar.gz",
	}
	for _, n := range existing {
		if err := os.WriteFile(filepath.Join(dir, n), bytes.Repeat([]byte("x"), 1024), 0o600); err != nil {
			t.Fatalf("seed %s: %v", n, err)
		}
	}

	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "data.dat"), []byte("payload"), 0o600); err != nil {
		t.Fatalf("seed src: %v", err)
	}

	cfg := DefaultBackupConfig()
	cfg.BackupDir = dir
	cfg.MaxBackups = 1 // retention would delete two of the three
	cfg.Compression = "zstandard"

	if _, err := CreateBackup(src, "pebble", cfg); err == nil {
		t.Fatal("a bad compression name must fail the backup")
	}

	after, err := ListBackups(dir)
	if err != nil {
		t.Fatalf("ListBackups: %v", err)
	}
	if len(after) != len(existing) {
		t.Fatalf("a failed backup destroyed history: %d archives remain of %d "+
			"(retention ran before the config error was detected)", len(after), len(existing))
	}
}

// TestBadLevelDoesNotPruneBackups is the same guard for an out-of-range level,
// which reaches gzip.NewWriterLevel and fails just as late.
func TestBadLevelDoesNotPruneBackups(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{
		"audiobooks_pebble_20260101_000001.tar.gz",
		"audiobooks_pebble_20260102_000002.tar.gz",
	} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o600); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "d.dat"), []byte("p"), 0o600); err != nil {
		t.Fatalf("seed src: %v", err)
	}

	cfg := DefaultBackupConfig()
	cfg.BackupDir = dir
	cfg.MaxBackups = 1
	cfg.Compression = backup.CompressionGzip
	cfg.CompressionLevel = 99

	if _, err := CreateBackup(src, "pebble", cfg); err == nil {
		t.Fatal("an out-of-range gzip level must fail the backup")
	}
	after, _ := ListBackups(dir)
	if len(after) != 2 {
		t.Fatalf("a failed backup destroyed history: %d of 2 archives remain", len(after))
	}
}

// TestListBackupsIgnoresForeignArchives: backup_dir may be a shared directory.
// A foreign .tar must not become a retention deletion target, and must not make
// newestBackupAge report a fresh backup and suppress the real one.
func TestListBackupsIgnoresForeignArchives(t *testing.T) {
	dir := t.TempDir()
	ours := "audiobooks_pebble_20260829_010203.tar.zst"
	foreign := []string{"nightly-etc.tar", "photos-2025.tar.gz", "random.tar.zst"}

	if err := os.WriteFile(filepath.Join(dir, ours), []byte("x"), 0o600); err != nil {
		t.Fatalf("seed: %v", err)
	}
	for _, n := range foreign {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o600); err != nil {
			t.Fatalf("seed %s: %v", n, err)
		}
	}

	got, err := ListBackups(dir)
	if err != nil {
		t.Fatalf("ListBackups: %v", err)
	}
	if len(got) != 1 || got[0].Filename != ours {
		var names []string
		for _, b := range got {
			names = append(names, b.Filename)
		}
		t.Fatalf("only this program's archives may be listed; got [%s] -- "+
			"foreign files here become retention DELETION targets and suppress auto-backup",
			strings.Join(names, ", "))
	}
}

// sniffCompression names the compression f's magic bytes declare: what a
// reader decompresses by, whatever the file's name says.
func sniffCompression(t *testing.T, f *os.File) string {
	t.Helper()
	var magic [4]byte
	n, err := io.ReadFull(f, magic[:])
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("read archive magic: %v", err)
	}
	switch {
	case n >= 2 && magic[0] == 0x1f && magic[1] == 0x8b:
		return backup.CompressionGzip
	case n == 4 && magic == [4]byte{0x28, 0xb5, 0x2f, 0xfd}:
		return backup.CompressionZstd
	default:
		return backup.CompressionNone
	}
}
