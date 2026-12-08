// file: internal/backup/legacy_archive_test.go
// version: 1.0.0
// guid: 65879a5b-23f7-430e-83f0-3da7a015ea51
// last-edited: 2026-12-08

package backup

import (
	"archive/tar"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
)

// archiveConfig and archiveInfo are the parts of HEAD's backup writer the
// extraction tests here use. The writer itself is test fixture code in
// internal/testutil/legacybackup since the F8 backup flip; a test in this
// package cannot import it (it imports this package), so these tests write
// the same layout themselves: one gzip tar whose entries sit under the
// source's base name, and a sha256sum(1) sidecar beside it.
type archiveConfig struct {
	BackupDir        string
	CompressionLevel int
}

type archiveInfo struct {
	Path     string
	Checksum string
}

// writeLegacyArchive archives src (a file or a directory) into
// cfg.BackupDir the way HEAD's CreateBackup did, with its checksum sidecar.
func writeLegacyArchive(src string, cfg archiveConfig) (archiveInfo, error) {
	if err := os.MkdirAll(cfg.BackupDir, 0o755); err != nil {
		return archiveInfo{}, err
	}
	codec, err := ResolveCodec(CompressionGzip)
	if err != nil {
		return archiveInfo{}, err
	}
	path := filepath.Join(cfg.BackupDir, "audiobooks_test_"+filepath.Base(src)+codec.Extension())
	f, err := os.Create(path)
	if err != nil {
		return archiveInfo{}, err
	}
	defer f.Close()
	zw, err := codec.NewWriter(f, cfg.CompressionLevel)
	if err != nil {
		return archiveInfo{}, err
	}
	tw := tar.NewWriter(zw)
	root := filepath.Dir(src)
	err = filepath.Walk(src, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		hdr, err := tar.FileInfoHeader(fi, "")
		if err != nil {
			return err
		}
		hdr.Name = filepath.ToSlash(rel)
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if !fi.Mode().IsRegular() {
			return nil
		}
		r, err := os.Open(p)
		if err != nil {
			return err
		}
		defer r.Close()
		_, err = io.Copy(tw, r)
		return err
	})
	if err != nil {
		return archiveInfo{}, err
	}
	if err := tw.Close(); err != nil {
		return archiveInfo{}, err
	}
	if err := zw.Close(); err != nil {
		return archiveInfo{}, err
	}
	if err := f.Close(); err != nil {
		return archiveInfo{}, err
	}
	sum, err := fileSHA256(path)
	if err != nil {
		return archiveInfo{}, err
	}
	if err := writeSidecar(path, sum); err != nil {
		return archiveInfo{}, err
	}
	return archiveInfo{Path: path, Checksum: sum}, nil
}

// fileSHA256 is the hex SHA-256 of the file at path.
func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// writeSidecar writes the sha256sum(1) line CreateBackup wrote beside path.
func writeSidecar(path, sum string) error {
	return os.WriteFile(checksumSidecarPath(path), []byte(sum+"  "+filepath.Base(path)+"\n"), 0o644)
}
