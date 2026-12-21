// file: internal/chaptercopy/chaptercopy_test.go
// guid: 50eda0fd-cea5-426b-9e22-e6fea9abea80

package chaptercopy

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// fixtures builds, under dir: book.m4a (100 s of varying audio with three
// chapters), copy.mp3 (the same audio re-encoded, no chapters), other.mp3 (a
// different signal of the same length) and short.mp3 (the same audio, 60 s).
func fixtures(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}
	dir := t.TempDir()
	meta := filepath.Join(dir, "meta.txt")
	if err := os.WriteFile(meta, []byte(";FFMETADATA1\n"+
		"[CHAPTER]\nTIMEBASE=1/1000\nSTART=0\nEND=30000\ntitle=One\n"+
		"[CHAPTER]\nTIMEBASE=1/1000\nSTART=30000\nEND=70000\ntitle=Two\n"+
		"[CHAPTER]\nTIMEBASE=1/1000\nSTART=70000\nEND=100000\ntitle=Three\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Speech-like loudness changes: noise gated by a slow, irregular tremolo.
	src := "anoisesrc=d=100:c=pink:seed=7,volume='0.2+0.8*abs(sin(t*1.3)*sin(t*0.37))':eval=frame"
	other := "anoisesrc=d=100:c=pink:seed=99,volume='0.2+0.8*abs(sin(t*2.1)*sin(t*0.53))':eval=frame"
	run := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("ffmpeg", append([]string{"-v", "error", "-y"}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("ffmpeg %v: %v: %s", args, err, out)
		}
	}
	run("-f", "lavfi", "-i", src, "-i", meta, "-map_metadata", "1", "-map_chapters", "1", "-c:a", "aac", "-b:a", "64k", filepath.Join(dir, "book.m4a"))
	run("-i", filepath.Join(dir, "book.m4a"), "-map_chapters", "-1", "-c:a", "libmp3lame", "-b:a", "64k", filepath.Join(dir, "copy.mp3"))
	run("-f", "lavfi", "-i", other, "-c:a", "libmp3lame", "-b:a", "64k", filepath.Join(dir, "other.mp3"))
	run("-i", filepath.Join(dir, "copy.mp3"), "-t", "60", "-c", "copy", filepath.Join(dir, "short.mp3"))
	return dir
}

func TestCompare(t *testing.T) {
	dir := fixtures(t)
	p := func(n string) string { return filepath.Join(dir, n) }
	ctx := context.Background()
	cases := []struct {
		name, target, source, reason string
	}{
		{"same audio in another codec", "copy.mp3", "book.m4a", ""},
		{"a different recording of the same length", "other.mp3", "book.m4a", ReasonOpening},
		{"a shorter copy", "short.mp3", "book.m4a", ReasonLength},
		{"a source with no chapters", "book.m4a", "copy.mp3", ReasonTargetHasOwn},
		{"neither has chapters", "other.mp3", "copy.mp3", ReasonNoMarkers},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v, err := Compare(ctx, Tools{}, p(c.target), p(c.source))
			if err != nil {
				t.Fatal(err)
			}
			if v.Reason != c.reason || v.Match != (c.reason == "") {
				t.Fatalf("verdict %+v, want reason %q", v, c.reason)
			}
			if v.Match && len(v.Chapters) != 3 {
				t.Fatalf("copied %d chapters, want 3", len(v.Chapters))
			}
			t.Logf("%s: corr %.4f offset %.3fs identical %v", c.name, v.Correlation, v.OffsetSec, v.IdenticalPCM)
		})
	}
}

func TestSameOpening_IdenticalAndSilence(t *testing.T) {
	pcm := make([]byte, sampleRate*2*20)
	for i := range len(pcm) / 2 {
		pcm[i*2] = byte(i * 7)
		pcm[i*2+1] = byte(i / 300)
	}
	if same, _, _ := SameOpening(pcm, append([]byte(nil), pcm...)); !same {
		t.Fatal("identical buffers are not identical")
	}
	silent := make([]byte, len(pcm))
	if same, corr, _ := SameOpening(silent, append(silent[:0:0], pcm...)); same || corr >= MinCorrelation {
		t.Fatalf("silence matched audio: corr %.3f", corr)
	}
}
