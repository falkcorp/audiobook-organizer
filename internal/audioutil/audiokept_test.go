// file: internal/audioutil/audiokept_test.go
// guid: 71064ef4-b2ba-4223-921c-dc6938d3ba14

package audioutil

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/testutil/tooltest"
)

// tone writes seconds of a sine tone to dir/name in the codec its extension names.
func tone(t *testing.T, dir, name string, seconds string, extra ...string) string {
	t.Helper()
	tooltest.RequireAll(t, "ffmpeg", "ffprobe")
	path := filepath.Join(dir, name)
	args := append([]string{"-nostdin", "-v", "error", "-y", "-f", "lavfi", "-i", "sine=frequency=440:duration=" + seconds}, extra...)
	if out, err := exec.Command("ffmpeg", append(args, path)...).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v: %s", err, out)
	}
	return path
}

func convert(t *testing.T, in, out string, args ...string) string {
	t.Helper()
	all := append([]string{"-nostdin", "-v", "error", "-y", "-i", in}, args...)
	if b, err := exec.Command("ffmpeg", append(all, out)...).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v: %s", err, b)
	}
	return out
}

func TestCheckSameAudio(t *testing.T) {
	dir := t.TempDir()
	src := tone(t, dir, "src.m4b", "8")
	copied := convert(t, src, filepath.Join(dir, "copied.m4b"), "-c", "copy", "-movflags", "+faststart")
	if err := CheckSameAudio(context.Background(), src, copied); err != nil {
		t.Errorf("a stream copy holds the same audio: %v", err)
	}
	short := convert(t, src, filepath.Join(dir, "short.m4b"), "-c", "copy", "-t", "5")
	if err := CheckSameAudio(context.Background(), src, short); !errors.Is(err, ErrAudioLost) {
		t.Errorf("a copy missing 3 of 8 seconds: got %v, want ErrAudioLost", err)
	}
}

func TestAudioHash(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	src := tone(t, dir, "src.mp3", "3")
	hash := func(path string) string {
		t.Helper()
		sum, err := AudioHash(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		return sum
	}
	tagged := convert(t, src, filepath.Join(dir, "tagged.mp3"), "-c", "copy", "-metadata", "title=Other")
	if hash(src) != hash(tagged) {
		t.Error("a tag write must not change the audio hash")
	}
	short := convert(t, src, filepath.Join(dir, "short.mp3"), "-c", "copy", "-t", "2")
	if hash(src) == hash(short) {
		t.Error("shorter audio must hash differently")
	}
	junk := filepath.Join(dir, "junk.mp3")
	if err := os.WriteFile(junk, []byte("not audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	if sum, err := AudioHash(ctx, junk); err == nil {
		t.Errorf("a file with no audio must be an error, got %q", sum)
	}
}

func TestCheckNoAudioLost(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	src := tone(t, dir, "src.m4b", "20", "-ar", "44100")

	full := convert(t, src, filepath.Join(dir, "full.m4b"), "-c:a", "aac", "-b:a", "64k", "-ar", "22050")
	if err := CheckNoAudioLost(ctx, []string{src}, full); err != nil {
		t.Errorf("a whole re-encode at another sample rate: %v", err)
	}
	short := convert(t, src, filepath.Join(dir, "short.m4b"), "-c:a", "aac", "-t", "12")
	if err := CheckNoAudioLost(ctx, []string{src}, short); !errors.Is(err, ErrAudioLost) {
		t.Errorf("an output missing 8 of 20 seconds: got %v, want ErrAudioLost", err)
	}

	mp3s := []string{tone(t, dir, "1.mp3", "6"), tone(t, dir, "2.mp3", "7")}
	list := filepath.Join(dir, "list.txt")
	if err := os.WriteFile(list, []byte("file '1.mp3'\nfile '2.mp3'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	joined := filepath.Join(dir, "joined.m4b")
	if b, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-y", "-f", "concat", "-safe", "0", "-i", list, "-c:a", "aac", joined).CombinedOutput(); err != nil {
		t.Fatalf("concat: %v: %s", err, b)
	}
	if err := CheckNoAudioLost(ctx, mp3s, joined); err != nil {
		t.Errorf("two files joined whole: %v", err)
	}
	first := convert(t, mp3s[0], filepath.Join(dir, "first.m4b"), "-c:a", "aac")
	if err := CheckNoAudioLost(ctx, mp3s, first); !errors.Is(err, ErrAudioLost) {
		t.Errorf("the second of two files is missing: got %v, want ErrAudioLost", err)
	}
}

// ffmpeg skips audio it cannot decode and still exits 0, and the gap is hidden
// in the timestamps, so the output shows the full length.
func TestCheckNoAudioLost_UndecodableStretch(t *testing.T) {
	dir := t.TempDir()
	src := tone(t, dir, "src.m4b", "30")
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	for i := len(b) / 4; i < len(b)*3/4; i++ {
		b[i] = 0xff
	}
	if err := os.WriteFile(src, b, 0o600); err != nil {
		t.Fatal(err)
	}
	out := convert(t, src, filepath.Join(dir, "out.m4b"), "-c:a", "aac")
	if err := CheckNoAudioLost(context.Background(), []string{src}, out); !errors.Is(err, ErrAudioLost) {
		t.Errorf("half the audio could not be decoded: got %v, want ErrAudioLost", err)
	}
}

// The index of an M4B says how long it is, so a file whose end is missing shows
// it even though everything ffmpeg can still read is fine.
func TestCheckNotCutShort(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	src := tone(t, dir, "src.m4b", "20", "-movflags", "+faststart")
	if err := CheckNotCutShort(ctx, src); err != nil {
		t.Errorf("a whole file: %v", err)
	}
	mp3 := tone(t, dir, "src.mp3", "20", "-write_xing", "0")
	if err := CheckNotCutShort(ctx, mp3); err != nil {
		t.Errorf("an MP3 without a header has no stated length: %v", err)
	}
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src, b[:len(b)*2/3], 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CheckNotCutShort(ctx, src); !errors.Is(err, ErrAudioCutShort) {
		t.Errorf("a file missing its last third: got %v, want ErrAudioCutShort", err)
	}
	out := convert(t, src, filepath.Join(dir, "out.m4b"), "-c:a", "aac")
	if err := CheckNoAudioLost(ctx, []string{src}, out); !errors.Is(err, ErrAudioCutShort) {
		t.Errorf("re-encoding a cut file: got %v, want ErrAudioCutShort", err)
	}
}
