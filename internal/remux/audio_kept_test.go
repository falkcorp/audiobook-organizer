// file: internal/remux/audio_kept_test.go
// guid: 5b83f085-a40c-40c1-a805-b99c54efef87

package remux

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/audioutil"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/tooltest"
)

func toneBook(t *testing.T) (path string, content []byte) {
	t.Helper()
	tooltest.RequireAll(t, "ffmpeg", "ffprobe")
	path = filepath.Join(t.TempDir(), "book.m4b")
	if out, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-y", "-f", "lavfi", "-i", "sine=duration=20",
		"-movflags", "+faststart", path).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v: %s", err, out)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return path, content
}

func requireUntouched(t *testing.T, path string, before []byte) {
	t.Helper()
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Errorf("the original was replaced: %d bytes became %d", len(before), len(after))
	}
	if _, err := os.Stat(path + ".remux.tmp"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the temp file was left behind: %v", err)
	}
}

var rewrites = map[string]func(context.Context, string) error{"remux": RemuxFile, "transcode": TranscodeFile}

func TestRewrite_ReplacesAFileWhoseAudioIsKept(t *testing.T) {
	for name, rewrite := range rewrites {
		t.Run(name, func(t *testing.T) {
			path, before := toneBook(t)
			if err := rewrite(context.Background(), path); err != nil {
				t.Fatal(err)
			}
			after, err := os.ReadFile(path)
			if err != nil || bytes.Equal(before, after) {
				t.Errorf("the file was not rewritten (err=%v)", err)
			}
		})
	}
}

// An ffmpeg that stops early and still exits 0 must not cost the book its end.
func TestRewrite_KeepsTheOriginalWhenTheOutputIsShort(t *testing.T) {
	for name, rewrite := range rewrites {
		t.Run(name, func(t *testing.T) {
			path, before := toneBook(t)
			real, err := exec.LookPath("ffmpeg")
			if err != nil {
				t.Fatal(err)
			}
			bin := t.TempDir()
			script := fmt.Sprintf("#!/bin/sh\ncase \"$*\" in *.remux.tmp) exec %s -t 9 \"$@\";; esac\nexec %s \"$@\"\n", real, real)
			if err := os.WriteFile(filepath.Join(bin, "ffmpeg"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
			if err := rewrite(context.Background(), path); !errors.Is(err, audioutil.ErrAudioLost) {
				t.Errorf("got %v, want ErrAudioLost", err)
			}
			requireUntouched(t, path, before)
		})
	}
}

// Rewriting a file that was cut short gives it a clean index over what is left,
// so nothing would ever report the damage again.
func TestRewrite_RefusesAFileThatIsCutShort(t *testing.T) {
	for name, rewrite := range rewrites {
		t.Run(name, func(t *testing.T) {
			path, content := toneBook(t)
			cut := content[:len(content)*2/3]
			if err := os.WriteFile(path, cut, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := rewrite(context.Background(), path); !errors.Is(err, audioutil.ErrAudioCutShort) {
				t.Errorf("got %v, want ErrAudioCutShort", err)
			}
			requireUntouched(t, path, cut)
		})
	}
}
