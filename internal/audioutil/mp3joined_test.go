// file: internal/audioutil/mp3joined_test.go
// guid: b5c8b3a3-40f0-49eb-b5bc-418f7bd3c763

package audioutil

import (
	"bytes"
	"context"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
)

// noiseMP3 writes secs seconds of tone and noise, which a VBR encoder does not
// collapse to its minimum bitrate the way it does silence.
func noiseMP3(t *testing.T, ffmpegPath, dir, name string, secs int, codec ...string) []byte {
	t.Helper()
	out := filepath.Join(dir, name)
	d := strconv.Itoa(secs)
	args := []string{"-v", "error", "-y",
		"-f", "lavfi", "-i", "sine=f=300:d=" + d,
		"-f", "lavfi", "-i", "anoisesrc=a=0.1:d=" + d,
		"-filter_complex", "amix", "-metadata", "title=" + name, "-c:a", "libmp3lame"}
	args = append(append(args, codec...), out)
	if o, err := exec.Command(ffmpegPath, args...).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v: %s", err, o)
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestProbeDurationSeconds_JoinedMP3IsMeasuredWhole(t *testing.T) {
	ffmpegPath, _ := b4RequireFFmpeg(t)
	dir := t.TempDir()
	vbr1 := noiseMP3(t, ffmpegPath, dir, "v1.mp3", 60, "-q:a", "6")
	vbr2 := noiseMP3(t, ffmpegPath, dir, "v2.mp3", 65, "-q:a", "6")
	low := noiseMP3(t, ffmpegPath, dir, "low.mp3", 90, "-ar", "22050", "-ac", "1", "-b:a", "32k")
	junk := bytes.Repeat([]byte{0xFF, 0xFB, 0x90, 0x00, 0x11}, 40<<10) // looks like frame headers, holds no frames

	cases := []struct {
		name  string
		parts [][]byte
		want  float64
	}{
		{"two vbr parts", [][]byte{vbr1, vbr2}, 125},
		{"parts of different rate and mode", [][]byte{vbr1, low}, 150},
		{"three parts", [][]byte{low, vbr1, vbr2}, 215},
		{"one part with a big unknown trailer", [][]byte{vbr1, junk}, 60},
		{"one part", [][]byte{vbr1}, 60},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "book.mp3")
			if err := os.WriteFile(p, bytes.Join(c.parts, nil), 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := ProbeDurationSeconds(context.Background(), "", p)
			if err != nil {
				t.Fatal(err)
			}
			if math.Abs(got-c.want) > 0.5 {
				t.Errorf("duration = %.3f, want about %.0f", got, c.want)
			}
		})
	}
}

// A piece of a longer recording keeps the whole recording's length header.
func TestProbeDurationSeconds_PieceOfALongerMP3IsMeasured(t *testing.T) {
	ffmpegPath, _ := b4RequireFFmpeg(t)
	for name, codec := range map[string][]string{"vbr": {"-q:a", "6"}, "cbr": {"-b:a", "64k"}} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			whole := noiseMP3(t, ffmpegPath, dir, "whole.mp3", 120, codec...)
			p := filepath.Join(dir, "piece.mp3")
			if err := os.WriteFile(p, whole[:len(whole)/4], 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := ProbeDurationSeconds(context.Background(), "", p)
			if err != nil {
				t.Fatal(err)
			}
			if math.Abs(got-30) > 1.5 {
				t.Errorf("duration = %.3f, want about 30", got)
			}
		})
	}
}

// An ordinary file must keep going to mediainfo/ffprobe: counting frames reads
// the whole file, which a library-wide scan cannot afford.
func TestMiscountedMP3Duration_LeavesOtherFilesAlone(t *testing.T) {
	ffmpegPath, _ := b4RequireFFmpeg(t)
	dir := t.TempDir()
	noiseMP3(t, ffmpegPath, dir, "vbr.mp3", 30, "-q:a", "6")
	noiseMP3(t, ffmpegPath, dir, "cbr.mp3", 30, "-b:a", "64k")
	noiseMP3(t, ffmpegPath, dir, "noheader.mp3", 30, "-q:a", "6", "-write_xing", "0")
	if err := os.WriteFile(filepath.Join(dir, "text.mp3"), []byte("not audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"vbr.mp3", "cbr.mp3", "noheader.mp3", "text.mp3", "missing.mp3"} {
		if _, miscounted, err := miscountedMP3Duration(context.Background(), filepath.Join(dir, n)); miscounted || err != nil {
			t.Errorf("%s: miscounted = %v, err = %v, want the ordinary probe", n, miscounted, err)
		}
	}
}

// A joined file that runs out of time has no length. Falling back to the header
// would store the wrong one as measured.
func TestProbeDurationSeconds_JoinedMP3TimeoutIsAnError(t *testing.T) {
	ffmpegPath, _ := b4RequireFFmpeg(t)
	dir := t.TempDir()
	part := noiseMP3(t, ffmpegPath, dir, "p.mp3", 60, "-b:a", "320k")
	p := filepath.Join(dir, "book.mp3")
	if err := os.WriteFile(p, bytes.Repeat(part, 3), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got, err := ProbeDurationSeconds(ctx, "", p); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, %v; want context.Canceled", got, err)
	}
}

func TestLengthHeader_VBRI(t *testing.T) {
	frame := make([]byte, 417)
	copy(frame, []byte{0xFF, 0xFB, 0x90, 0x00})
	copy(frame[36:], "VBRI")
	copy(frame[46:], []byte{0, 1, 0, 0})
	f, ok := parseMP3Frame(frame)
	if !ok || f.size != 417 || f.samples != 1152 || f.rate != 44100 {
		t.Fatalf("frame = %+v, %v", f, ok)
	}
	if n, is := f.lengthHeader(frame); !is || n != 1<<16 {
		t.Fatalf("lengthHeader = %d, %v", n, is)
	}
}
