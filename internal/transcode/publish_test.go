// file: internal/transcode/publish_test.go
// guid: e5b8cd81-bab2-4232-8435-d749ee491494

package transcode

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// oneBookStore is a transcodeStore holding one book and its files.
type oneBookStore struct {
	book  database.Book
	files []database.BookFile
}

func (s oneBookStore) GetBookByID(string) (*database.Book, error) { b := s.book; return &b, nil }
func (s oneBookStore) GetBookFiles(string) ([]database.BookFile, error) {
	return append([]database.BookFile(nil), s.files...), nil
}

type silentProgress struct{}

func (silentProgress) UpdateProgress(int, int, string) error { return nil }
func (silentProgress) Log(string, string, *string) error     { return nil }
func (silentProgress) IsCanceled() bool                      { return false }

// fakeFFmpeg is fakeFFmpegOnly for bodies that write no real audio: the check
// that the output kept the audio is switched off too.
func fakeFFmpeg(t *testing.T, body string) {
	t.Helper()
	real := checkAudioKept
	checkAudioKept = func(context.Context, []string, string) error { return nil }
	t.Cleanup(func() { checkAudioKept = real })
	fakeFFmpegOnly(t, body)
}

// fakeFFmpegOnly puts an ffmpeg first on PATH that runs body with $out set to
// the output path (ffmpeg's last argument). The rest of PATH stays, because the
// audio check needs the real ffprobe, wherever it is installed.
func fakeFFmpegOnly(t *testing.T, body string) {
	t.Helper()
	bin := t.TempDir()
	script := "#!/bin/sh\nfor out; do :; done\n" + body + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(bin, "ffmpeg"), []byte(script), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func runTranscode(t *testing.T, id, bookPath string, files ...string) (string, error) {
	t.Helper()
	s := oneBookStore{book: database.Book{ID: id, Title: "Book", FilePath: bookPath}}
	for i, f := range files {
		s.files = append(s.files, database.BookFile{ID: id + f, BookID: id, FilePath: f, TrackNumber: i + 1})
	}
	return Transcode(context.Background(), TranscodeOpts{BookID: id, KeepOriginal: true}, s, silentProgress{})
}

func write(t *testing.T, path, content string) string {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	return path
}

func requireContent(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, want, string(got), path)
}

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// Another book's M4B of the output's name used to be replaced by the output.
func TestTranscode_KeepsAnotherBooksFileOfTheSameName(t *testing.T) {
	fakeFFmpeg(t, `printf transcoded > "$out"`)
	dir := t.TempDir()
	mp3 := write(t, filepath.Join(dir, "Dune.mp3"), "mp3")
	other := write(t, filepath.Join(dir, "Dune.m4b"), "another edition")
	other1 := write(t, filepath.Join(dir, "Dune_copy1.m4b"), "a third edition")

	out, err := runTranscode(t, "b1", mp3, mp3)
	require.NoError(t, err)
	requireContent(t, other, "another edition")
	requireContent(t, other1, "a third edition")
	require.Equal(t, filepath.Join(dir, "Dune_copy2.m4b"), out)
	requireContent(t, out, "transcoded")
	require.ElementsMatch(t, []string{"Dune.mp3", "Dune.m4b", "Dune_copy1.m4b", "Dune_copy2.m4b"}, dirNames(t, dir))
}

// A book that is already the .m4b used to have its own original replaced.
func TestTranscode_KeepsItsOwnM4BInput(t *testing.T) {
	fakeFFmpeg(t, `printf transcoded > "$out"`)
	dir := t.TempDir()
	m4b := write(t, filepath.Join(dir, "Dune.m4b"), "original")

	out, err := runTranscode(t, "b1", m4b, m4b)
	require.NoError(t, err)
	requireContent(t, m4b, "original")
	require.Equal(t, filepath.Join(dir, "Dune_copy1.m4b"), out)
}

// A file that lands on the output's name while ffmpeg runs is kept too: the
// name is claimed when the output is published, not when the run starts.
func TestTranscode_KeepsAFileThatAppearsDuringTheRun(t *testing.T) {
	dir := t.TempDir()
	late := filepath.Join(dir, "Dune.m4b")
	fakeFFmpeg(t, `printf transcoded > "$out"; printf late > "`+late+`"`)
	mp3 := write(t, filepath.Join(dir, "Dune.mp3"), "mp3")

	out, err := runTranscode(t, "b1", mp3, mp3)
	require.NoError(t, err)
	requireContent(t, late, "late")
	require.Equal(t, filepath.Join(dir, "Dune_copy1.m4b"), out)
}

// The scratch names were fixed per output name, so two books of one name in a
// folder wrote to (and a failed one deleted) each other's scratch file.
func TestTranscode_FailureLeavesOtherRunsScratchAlone(t *testing.T) {
	fakeFFmpeg(t, `printf partial > "$out"; exit 1`)
	dir := t.TempDir()
	mp3 := write(t, filepath.Join(dir, "Dune.mp3"), "mp3")
	fixed := write(t, filepath.Join(dir, "Dune-transcode.tmp.m4b"), "someone else's")
	other := write(t, scratchPath(dir, "b2"), "book b2's")
	own := write(t, scratchPath(dir, "b1"), "left by a killed run of b1")

	_, err := runTranscode(t, "b1", mp3, mp3)
	require.Error(t, err)
	requireContent(t, fixed, "someone else's")
	requireContent(t, other, "book b2's")
	require.NoFileExists(t, own, "a killed run's scratch file is cleared by the book's next run")
	require.Len(t, dirNames(t, dir), 3)
}

func TestPublishOutput_WithoutHardlinksStillNeverReplaces(t *testing.T) {
	orig := linkFile
	linkFile = func(string, string) error { return os.ErrPermission }
	t.Cleanup(func() { linkFile = orig })
	dir := t.TempDir()
	taken := write(t, filepath.Join(dir, "Dune.m4b"), "taken")
	// A dangling symlink is a taken name as well.
	require.NoError(t, os.Symlink(filepath.Join(dir, "gone"), filepath.Join(dir, "Dune_copy1.m4b")))
	tmp := write(t, scratchPath(dir, "b1"), "new")

	out, err := publishOutput(tmp, taken)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(dir, "Dune_copy2.m4b"), out)
	requireContent(t, out, "new")
	requireContent(t, taken, "taken")
	require.NoFileExists(t, tmp)
	require.NoFileExists(t, filepath.Join(dir, "gone"))
}

func TestIsOutputName(t *testing.T) {
	planned := "/lib/Dune.m4b"
	for path, want := range map[string]bool{
		"/lib/Dune.m4b":         true,
		"/lib/Dune_copy1.m4b":   true,
		"/lib/Dune_copy12.m4b":  true,
		"/lib/Dune_copy.m4b":    false,
		"/lib/Dune_copy0.m4b":   false,
		"/lib/Dune_copy01.m4b":  false,
		"/lib/Dune_copy1x.m4b":  false,
		"/lib/Dune_copy1.mp3":   false,
		"/other/Dune_copy1.m4b": false,
		"/lib/Dune Messiah.m4b": false,
		"/lib/Dune_copy1/x.m4b": false,
	} {
		require.Equal(t, want, IsOutputName(planned, path), path)
	}
	require.True(t, strings.Contains(scratchPath("/lib", "b1"), "-transcode.tmp"), "CleanupStaleTempFiles matches on this")
}
