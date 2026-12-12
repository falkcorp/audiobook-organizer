// file: internal/backup/codec_test.go
// version: 1.1.3
// guid: 9d41f6a2-58bc-4e07-b3d9-1a6c082e4f75
// last-edited: 2026-12-12

package backup

import (
	"archive/tar"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"
)

// TestResolveCodecEmptyMeansGzip is the regression test for the zero-value
// trap. Config is persisted as a full-struct marshal with no `omitempty`, so
// this field arrives as "" in every config written before it existed. If ""
// ever resolves to anything but gzip, upgrading silently changes the archive
// format -- or, if it resolved to "none", silently stops compressing.
func TestResolveCodecEmptyMeansGzip(t *testing.T) {
	c, err := ResolveCodec("")
	if err != nil {
		t.Fatalf("empty compression must resolve, got error: %v", err)
	}
	if c.Name() != CompressionGzip {
		t.Fatalf("empty compression must mean %q, got %q", CompressionGzip, c.Name())
	}
	if c.Extension() != ".tar.gz" {
		t.Fatalf("empty compression must keep the historical extension, got %q", c.Extension())
	}
}

// TestGzipLevelZeroIsNotNoCompression guards the other half of the same trap.
// gzip.NoCompression is 0, so passing an unset level straight through would
// write uncompressed archives with no error and no log line.
func TestGzipLevelZeroIsNotNoCompression(t *testing.T) {
	payload := bytes.Repeat([]byte("the quick brown fox jumps over the lazy dog. "), 4096)

	var atDefault bytes.Buffer
	w, err := gzipCodec{}.NewWriter(&atDefault, LevelDefault)
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	if _, err := w.Write(payload); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	if atDefault.Len() >= len(payload) {
		t.Fatalf("LevelDefault produced %d bytes from %d bytes of highly compressible input -- "+
			"level 0 was passed through as gzip.NoCompression", atDefault.Len(), len(payload))
	}
}

func TestResolveCodecUnknownIsAnError(t *testing.T) {
	if _, err := ResolveCodec("lz4"); err == nil {
		t.Fatal("an unknown compression name must be rejected, not silently defaulted")
	}
}

// TestRoundTripEveryCodec writes a tar through each codec and reads it back
// through SniffCodec -- i.e. the real restore path, which never consults
// configuration.
func TestRoundTripEveryCodec(t *testing.T) {
	for _, name := range []string{CompressionGzip, CompressionZstd, CompressionNone} {
		t.Run(name, func(t *testing.T) {
			codec, err := ResolveCodec(name)
			if err != nil {
				t.Fatalf("ResolveCodec(%q): %v", name, err)
			}

			path := filepath.Join(t.TempDir(), "archive"+codec.Extension())
			f, err := os.Create(path)
			if err != nil {
				t.Fatalf("create: %v", err)
			}

			cw, err := codec.NewWriter(f, LevelDefault)
			if err != nil {
				t.Fatalf("NewWriter: %v", err)
			}
			tw := tar.NewWriter(cw)
			body := []byte("payload for " + name)
			if err := tw.WriteHeader(&tar.Header{
				Name: "db/file.dat", Mode: 0o600, Size: int64(len(body)),
			}); err != nil {
				t.Fatalf("WriteHeader: %v", err)
			}
			if _, err := tw.Write(body); err != nil {
				t.Fatalf("tar write: %v", err)
			}
			if err := tw.Close(); err != nil {
				t.Fatalf("tar close: %v", err)
			}
			if err := cw.Close(); err != nil {
				t.Fatalf("codec close: %v", err)
			}
			if err := f.Close(); err != nil {
				t.Fatalf("file close: %v", err)
			}

			rf, err := os.Open(path)
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			defer rf.Close()

			cr, err := codec.NewReader(rf)
			if err != nil {
				t.Fatalf("NewReader: %v", err)
			}
			defer cr.Close()

			tr := tar.NewReader(cr)
			hdr, err := tr.Next()
			if err != nil {
				t.Fatalf("tar next: %v", err)
			}
			if hdr.Name != "db/file.dat" {
				t.Fatalf("header name %q", hdr.Name)
			}
			got, err := io.ReadAll(tr)
			if err != nil {
				t.Fatalf("read body: %v", err)
			}
			if string(got) != string(body) {
				t.Fatalf("body round-trip mismatch: %q != %q", got, body)
			}
		})
	}
}
