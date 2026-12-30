// file: internal/metafetch/cover_embed_hash_test.go
// guid: 4d8b2f60-1a97-4e3c-8c52-b6e9a0d7f314

package metafetch

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/filehash"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/tooltest"
)

// Review round 4, item 1 (audit A3 item 9): embedding a cover rewrites the
// whole audio file, and EmbedCoverArtSafe was called with no book_file row, so
// the row kept the old file_hash and the next rescan treated the file as
// replaced. Real store, real mp3, real embed.
func TestEmbedCoverInBookFiles_RecordsNewFileHash(t *testing.T) {
	setEmbedCoverArt(t, true)
	ffmpeg := tooltest.Require(t, "ffmpeg")
	dir := t.TempDir()
	path := filepath.Join(dir, "book.mp3")
	gen := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "anullsrc=r=44100:cl=mono", "-t", "3",
		"-c:a", "libmp3lame", "-b:a", "64k", path)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v: %s", err, out)
	}

	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for x := range 16 {
		for y := range 16 {
			img.Set(x, y, color.RGBA{R: uint8(x * 16), G: uint8(y * 16), B: 128, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png: %v", err)
	}
	coverPath := filepath.Join(dir, "cover.png")
	if err := os.WriteFile(coverPath, buf.Bytes(), 0o644); err != nil {
		t.Fatalf("write cover: %v", err)
	}

	store, err := database.NewPebbleStore(filepath.Join(dir, "db"))
	if err != nil {
		t.Fatalf("NewPebbleStore: %v", err)
	}
	defer store.Close()
	book, err := store.CreateBook(&database.Book{Title: "Cover", FilePath: path})
	if err != nil {
		t.Fatalf("CreateBook: %v", err)
	}
	before, err := filehash.BookFileHash(path)
	if err != nil {
		t.Fatalf("BookFileHash: %v", err)
	}
	if err := store.CreateBookFile(&database.BookFile{BookID: book.ID, FilePath: path, FileHash: before}); err != nil {
		t.Fatalf("CreateBookFile: %v", err)
	}

	svc := NewService(store)
	svc.embedCoverInBookFiles(context.Background(), book, coverPath)

	after, err := filehash.BookFileHash(path)
	if err != nil {
		t.Fatalf("BookFileHash after: %v", err)
	}
	if after == before {
		t.Fatal("fixture error: the embed did not change the file's bytes")
	}
	row, err := store.GetBookFileByPath(path)
	if err != nil || row == nil {
		t.Fatalf("GetBookFileByPath: row=%v err=%v", row, err)
	}
	if row.FileHash != after {
		t.Errorf("FileHash = %q after the cover embed, want the new bytes' %q (old was %q)", row.FileHash, after, before)
	}
}

// setEmbedCoverArt sets the embed_cover_art setting for one test and restores
// the previous configuration on cleanup.
func setEmbedCoverArt(t *testing.T, on bool) {
	t.Helper()
	prev := config.Snapshot()
	config.Mutate(func(c *config.Config) { c.EmbedCoverArt = on })
	t.Cleanup(func() { config.Mutate(func(c *config.Config) { *c = prev }) })
}

// writeEmbedFixture writes a short ffmpeg-generated mp3 and a small PNG cover
// into dir and returns their paths. It skips when ffmpeg is not on PATH.
func writeEmbedFixture(t *testing.T, dir string) (audioPath, coverPath string) {
	t.Helper()
	ffmpeg := tooltest.Require(t, "ffmpeg")
	audioPath = filepath.Join(dir, "book.mp3")
	gen := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "anullsrc=r=44100:cl=mono", "-t", "3",
		"-c:a", "libmp3lame", "-b:a", "64k", audioPath)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v: %s", err, out)
	}
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for x := range 16 {
		for y := range 16 {
			img.Set(x, y, color.RGBA{R: uint8(x * 16), G: uint8(y * 16), B: 128, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png: %v", err)
	}
	coverPath = filepath.Join(dir, "cover.png")
	if err := os.WriteFile(coverPath, buf.Bytes(), 0o644); err != nil {
		t.Fatalf("write cover: %v", err)
	}
	return audioPath, coverPath
}

// The embed_cover_art setting gates the embed: off leaves the file's bytes
// alone, on rewrites them with the cover.
// Mutates global config.AppConfig: must not be made parallel.
func TestEmbedCoverInBookFiles_RespectsEmbedCoverArt(t *testing.T) {
	for _, tc := range []struct {
		name        string
		on          bool
		wantChanged bool
	}{
		{"flag off leaves the file untouched", false, false},
		{"flag on embeds the cover", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path, coverPath := writeEmbedFixture(t, dir)
			setEmbedCoverArt(t, tc.on)

			store, err := database.NewPebbleStore(filepath.Join(dir, "db"))
			if err != nil {
				t.Fatalf("NewPebbleStore: %v", err)
			}
			defer store.Close()
			book, err := store.CreateBook(&database.Book{Title: "Cover", FilePath: path})
			if err != nil {
				t.Fatalf("CreateBook: %v", err)
			}
			before, err := filehash.BookFileHash(path)
			if err != nil {
				t.Fatalf("BookFileHash: %v", err)
			}

			NewService(store).embedCoverInBookFiles(context.Background(), book, coverPath)

			after, err := filehash.BookFileHash(path)
			if err != nil {
				t.Fatalf("BookFileHash after: %v", err)
			}
			if changed := after != before; changed != tc.wantChanged {
				t.Errorf("file changed = %v with embed_cover_art=%v, want %v", changed, tc.on, tc.wantChanged)
			}
		})
	}
}

// Issue 6069: a book with a second copy at its own path gets the cover in both
// files, like the tags. It used to reach only the second copy.
// Mutates global config.AppConfig: must not be made parallel.
func TestEmbedCoverInBookFiles_ReachesBothCopiesOfABook(t *testing.T) {
	setEmbedCoverArt(t, true)
	dir := t.TempDir()
	recorded, coverPath := writeEmbedFixture(t, dir)
	data, err := os.ReadFile(recorded)
	if err != nil {
		t.Fatal(err)
	}
	second := filepath.Join(dir, "second"+filepath.Ext(recorded))
	if err := os.WriteFile(second, data, 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := database.NewPebbleStore(filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	store.WaitForWarmup()
	book, err := store.CreateBook(&database.Book{Title: "Cover", FilePath: second})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateBookFile(&database.BookFile{BookID: book.ID, FilePath: recorded}); err != nil {
		t.Fatal(err)
	}

	NewService(store).embedCoverInBookFiles(context.Background(), book, coverPath)

	for _, p := range []string{recorded, second} {
		if got, err := os.ReadFile(p); err != nil || bytes.Equal(got, data) {
			t.Errorf("%s has no cover (read error: %v)", filepath.Base(p), err)
		}
	}
}
