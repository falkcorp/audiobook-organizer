// file: internal/testutil/tooltest/silent_audio.go
// version: 1.0.0
// guid: 7a2d5e91-0c38-4f6b-8d14-b5e93a60c7f2
// last-edited: 2026-12-02

package tooltest

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// WriteSilentAudio writes a real, silent audio file of the given length to
// path, in the container its extension names (.m4b/.m4a as MPEG-4 AAC, anything
// else as MP3). It skips the test unless ffmpeg and ffprobe are usable, since a
// scan reads the file with both.
//
// The tiny files in testdata/fixtures last 0.1 s, which a duration probe
// reports as 0 s, so they cannot stand in for a book the pipeline must accept
// as "audio that reads": the auto-organize hook holds back a book with no
// duration. Use this when a test needs a duration of at least one second.
func WriteSilentAudio(t testing.TB, path string, seconds int) {
	t.Helper()
	RequireAll(t, "ffmpeg", "ffprobe")
	ffmpeg := Require(t, "ffmpeg")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("creating the folder for %s: %v", path, err)
	}
	args := []string{
		"-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "anullsrc=r=44100:cl=mono",
		"-t", fmt.Sprintf("%d", seconds),
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".m4b", ".m4a":
		args = append(args, "-c:a", "aac", "-b:a", "32k", "-f", "ipod")
	default:
		args = append(args, "-c:a", "libmp3lame", "-b:a", "32k", "-f", "mp3")
	}
	args = append(args, path)
	if out, err := exec.Command(ffmpeg, args...).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg writing %s: %v: %s", path, err, out)
	}
}
