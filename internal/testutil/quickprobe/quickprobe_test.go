// file: internal/testutil/quickprobe/quickprobe_test.go
// guid: 9f6f3c8c-bc45-4ecc-bb53-b914637d71d9

package quickprobe

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// probe runs whatever ffprobe is on PATH the way audioutil does.
func probe(t *testing.T, path string) (stdout string, exit int) {
	t.Helper()
	cmd := exec.Command("ffprobe", "-v", "error", "-show_entries", "format=duration",
		"-of", "default=noprint_wrappers=1:nokey=1", path)
	var out bytes.Buffer
	cmd.Stdout = &out
	err := cmd.Run()
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) {
		t.Fatalf("ffprobe %s: %v", path, err)
	}
	return strings.TrimSpace(out.String()), cmd.ProcessState.ExitCode()
}

// The stand-in must give the real tool's answer for every file, or a scanner
// test would pass on a scan that never happens.
func TestInstall_AnswersLikeTheRealFFprobe(t *testing.T) {
	real, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("no ffprobe on PATH")
	}
	dir := t.TempDir()
	id3 := "ID3\x03\x00\x00\x00\x00\x00\x15TALB\x00\x00\x00\x0b\x00\x00\x00The Bible1"
	files := map[string]string{
		"text.mp3":       "fake audio content",
		"text.m4b":       "fake audio content",
		"text.m4a":       "x",
		"text.flac":      "test audio content",
		"text.ogg":       "test audio content",
		"empty.mp3":      "",
		"it's $HOME.mp3": "a name the shell must not expand",
		"tagged.mp3":     id3 + "payload 01.mp3",
		"32k.mp3":        strings.Repeat("a", 32<<10),
		"32k.m4b":        strings.Repeat("a", 32<<10),
		"long.mp3":       strings.Repeat("a", 1<<20),
		"ff.mp3":         "text with a \xff in it",
		"moov.m4b":       "\x00\x00\x00\x08moov",
	}
	paths := []string{filepath.Join(dir, "missing.mp3")}
	for name, body := range files {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, p)
	}
	if ffmpeg, err := exec.LookPath("ffmpeg"); err == nil {
		// A WAV or FLAC file named .mp3 is still sound to ffprobe.
		for name, format := range map[string]string{
			"sound.mp3": "mp3", "sound.m4b": "mp4", "wav.mp3": "wav", "flac.mp3": "flac",
		} {
			sound := filepath.Join(dir, name)
			if out, err := exec.Command(ffmpeg, "-v", "error", "-f", "lavfi", "-i",
				"sine=frequency=440:duration=1", "-f", format, sound).CombinedOutput(); err != nil {
				t.Fatalf("ffmpeg %s: %v: %s", name, err, out)
			}
			paths = append(paths, sound)
		}
	}

	type answer struct {
		out  string
		exit int
	}
	want := map[string]answer{}
	for _, p := range paths {
		out, exit := probe(t, p)
		want[p] = answer{out, exit}
	}

	restore, err := Install()
	if err != nil {
		t.Fatal(err)
	}
	if now, _ := exec.LookPath("ffprobe"); now == real {
		t.Fatal("Install left the real ffprobe first on PATH")
	}
	for _, p := range paths {
		out, exit := probe(t, p)
		if got := (answer{out, exit}); got != want[p] {
			t.Errorf("%s: stand-in answered %+v, ffprobe %+v", filepath.Base(p), got, want[p])
		}
	}
	restore()
	if now, _ := exec.LookPath("ffprobe"); now != real {
		t.Errorf("after restore ffprobe is %s, want %s", now, real)
	}
}
