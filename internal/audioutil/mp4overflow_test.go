// file: internal/audioutil/mp4overflow_test.go
// guid: 813bbdd7-129d-40ff-bf06-51e9e7c90895

package audioutil

import (
	"bytes"
	"context"
	"encoding/binary"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// m4aWithMovieScale makes a 60 s M4A and rewrites its movie timescale, with the
// movie and track lengths a writer that wraps at 32 bits would store.
func m4aWithMovieScale(t *testing.T, ffmpegPath string, scale uint32) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "book.m4a")
	if o, err := exec.Command(ffmpegPath, "-v", "error", "-y", "-f", "lavfi", "-i", "sine=f=300:d=60",
		"-c:a", "aac", "-b:a", "48k", p).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v: %s", err, o)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	mvhd, tkhd := bytes.Index(b, []byte("mvhd")), bytes.Index(b, []byte("tkhd"))
	if mvhd < 0 || tkhd < 0 {
		t.Fatal("no mvhd or tkhd in the fixture")
	}
	wrapped := uint32(uint64(60) * uint64(scale))
	binary.BigEndian.PutUint32(b[mvhd+4+12:], scale)
	binary.BigEndian.PutUint32(b[mvhd+4+16:], wrapped)
	binary.BigEndian.PutUint32(b[tkhd+4+20:], wrapped)
	// Drop the edit list, whose length is in the movie timescale too.
	if i := bytes.Index(b, []byte("edts")); i > 0 {
		copy(b[i:], "free")
	}
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestProbeDurationSeconds_MP4LengthTooBigForItsHeaders(t *testing.T) {
	ffmpegPath, _ := b4RequireFFmpeg(t)
	// 60 s at 100,000,000 ticks does not fit 32 bits, as 17.5 h at 90,000 does not.
	p := m4aWithMovieScale(t, ffmpegPath, 100_000_000)
	got, err := ProbeDurationSeconds(context.Background(), "", p)
	if err != nil || math.Abs(got-60) > 0.5 {
		t.Fatalf("duration = %v, %v; want about 60", got, err)
	}
	if _, ok := mp4SoundDuration(p); !ok {
		t.Fatal("the overflow was not recognised")
	}
}

func TestMP4SoundDuration_LeavesOtherFilesAlone(t *testing.T) {
	ffmpegPath, _ := b4RequireFFmpeg(t)
	fits := m4aWithMovieScale(t, ffmpegPath, 90_000)
	whole, err := os.ReadFile(fits)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	write := func(name string, b []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for name, p := range map[string]string{
		"fits":      fits,
		"cut short": write("cut.m4b", whole[:len(whole)-200]),
		"not mp4":   write("text.m4b", []byte("this is not an mp4 file at all")),
		"empty":     write("empty.m4b", nil),
		"missing":   filepath.Join(dir, "missing.m4b"),
	} {
		if secs, ok := mp4SoundDuration(p); ok {
			t.Errorf("%s: answered %v, want the ordinary probe", name, secs)
		}
	}
}

// A book whose sound was cut short keeps a movie header (and chapter track) of
// the full length; what plays is the sound.
func TestProbeDurationSeconds_MP4MovieLongerThanItsSound(t *testing.T) {
	ffmpegPath, _ := b4RequireFFmpeg(t)
	p := m4aWithMovieScale(t, ffmpegPath, 1000)
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	mvhd := bytes.Index(b, []byte("mvhd"))
	for _, tc := range []struct {
		movieSec uint32
		want     bool
	}{{61, false}, {110, false}, {140, true}} {
		binary.BigEndian.PutUint32(b[mvhd+4+16:], tc.movieSec*1000)
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		secs, ok := mp4SoundDuration(p)
		if ok != tc.want || ok && math.Abs(secs-60) > 0.5 {
			t.Errorf("movie of %d s over 60 s of sound: got %v, %v; want answered=%v", tc.movieSec, secs, ok, tc.want)
		}
	}
	got, err := ProbeDurationSeconds(context.Background(), "", p)
	if err != nil || math.Abs(got-60) > 0.5 {
		t.Fatalf("duration = %v, %v; want about 60", got, err)
	}
}
