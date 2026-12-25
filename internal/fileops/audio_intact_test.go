// file: internal/fileops/audio_intact_test.go
// guid: 68d93077-2813-4a31-b2b3-98f2b99d5f47

package fileops

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/testutil/tooltest"
	"github.com/stretchr/testify/require"
	taglib "go.senan.xyz/taglib"
)

// noiseFile writes 20 s of noise to dir/name with ffmpeg. Noise, because the
// frames of silence are all alike and hide a shift.
func noiseFile(t *testing.T, name string, codec ...string) string {
	t.Helper()
	ffmpeg := tooltest.Require(t, "ffmpeg")
	path := filepath.Join(t.TempDir(), name)
	args := append([]string{"-v", "error", "-y", "-f", "lavfi", "-i", "anoisesrc=d=20:seed=1:r=44100", "-ac", "1"}, codec...)
	out, err := exec.Command(ffmpeg, append(args, path)...).CombinedOutput()
	require.NoError(t, err, string(out))
	return path
}

// oggVorbis uses ffmpeg's own Vorbis encoder (stereo only, marked experimental):
// Homebrew's ffmpeg has no libvorbis.
var oggVorbis = []string{"-c:a", "vorbis", "-strict", "experimental", "-ac", "2"}

// bigTag is larger than any padding, so writing it moves the audio of a file
// whose tags come first.
func bigTag(path string) error {
	return taglib.WriteTags(path, map[string][]string{"TITLE": {"New"}, "COMMENT": {strings.Repeat("x", 9000)}}, 0)
}

// requireUntouched checks that path holds want and that nothing is left beside it.
func requireUntouched(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.True(t, bytes.Equal(want, got), "the original was changed")
	entries, err := os.ReadDir(filepath.Dir(path))
	require.NoError(t, err)
	require.Len(t, entries, 1, "a temp file or backup was left behind")
}

func TestWriteTagsSafe_RealTagWritesPassTheAudioCheck(t *testing.T) {
	for name, codec := range map[string][]string{
		"moov-first.m4b": {"-c:a", "aac", "-movflags", "+faststart", "-f", "ipod"},
		"moov-last.m4b":  {"-c:a", "aac", "-f", "ipod"},
		"a.mp3":          {"-c:a", "libmp3lame"},
		"no-tags.mp3":    {"-c:a", "libmp3lame", "-id3v2_version", "0", "-write_xing", "0"},
		"id3v1.mp3":      {"-c:a", "libmp3lame", "-write_id3v1", "1", "-metadata", "title=Old"},
		"low-rate.mp3":   {"-c:a", "libmp3lame", "-ar", "22050", "-b:a", "32k"},
		"a.flac":         {"-c:a", "flac"},
		"a.wav":          {"-c:a", "pcm_s16le"},
		"a.ogg":          oggVorbis,
		"a.opus":         {"-c:a", "libopus"},
		"mp4-called.mp3": {"-c:a", "aac", "-f", "ipod"},
	} {
		t.Run(name, func(t *testing.T) {
			path := noiseFile(t, name, codec...)
			f, err := openAudio(path)
			require.NoError(t, err)
			kind, err := sniffAudio(f)
			require.NoError(t, f.Close())
			require.NoError(t, err)
			require.NotEqual(t, audioUnknown, kind, "the check would be skipped")
			if name == "mp4-called.mp3" {
				return // TagLib goes by the name and cannot write this one
			}

			// Growing, then shrinking, then removing the tags.
			for _, write := range []func(string) error{
				bigTag,
				func(p string) error { return taglib.WriteTags(p, map[string][]string{"COMMENT": {"short"}}, 0) },
				func(p string) error { return taglib.WriteTags(p, map[string][]string{"TITLE": {"Only"}}, taglib.Clear) },
			} {
				_, _, err = WriteTagsSafe(path, write, WriteTagsSafeOptions{})
				require.NoError(t, err)
			}
			tags, err := taglib.ReadTags(path)
			require.NoError(t, err)
			require.Equal(t, []string{"Only"}, tags["TITLE"])
		})
	}
}

// growStopped does what TagLib does when a save stops partway: room for grown
// is made at the end of the moov atom, one buffer at a time from the front, up
// to stop bytes, and the chunk offsets are not corrected. It reports success.
func growStopped(grown, stop int) func(string) error {
	return func(path string) error {
		old, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		at := 0
		for string(old[at+4:at+8]) != "moov" {
			at += int(binary.BigEndian.Uint32(old[at:]))
		}
		moov := int(binary.BigEndian.Uint32(old[at:]))
		end := at + moov
		free := make([]byte, grown)
		binary.BigEndian.PutUint32(free, uint32(grown))
		copy(free[4:], "free")
		whole := append(append(append([]byte{}, old[:end]...), free...), old[end:]...)
		binary.BigEndian.PutUint32(whole[at:], uint32(moov+grown))
		if stop < len(old) {
			whole = append(whole[:stop], old[stop:]...)
		}
		return os.WriteFile(path, whole, 0o600)
	}
}

func TestWriteTagsSafe_RefusesACopyWhoseAudioChanged(t *testing.T) {
	m4b := []string{"-c:a", "aac", "-movflags", "+faststart", "-f", "ipod"}
	cut := func(p string) error {
		if err := bigTag(p); err != nil {
			return err
		}
		fi, err := os.Stat(p)
		if err != nil {
			return err
		}
		return os.Truncate(p, fi.Size()*2/3)
	}
	flip := func(p string) error {
		if err := bigTag(p); err != nil {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		b[len(b)*2/3] ^= 0x55
		return os.WriteFile(p, b, 0o600)
	}
	for name, tc := range map[string]struct {
		file  string
		codec []string
		write func(string) error
	}{
		"mp4 stopped partway through moving the audio": {"a.m4b", m4b, growStopped(992, 100_000)},
		"mp4 moved whole but its index not corrected":  {"a.m4b", m4b, growStopped(992, 1<<30)},
		"mp4 cut short":  {"a.m4b", m4b, cut},
		"mp4 one byte":   {"a.m4b", m4b, flip},
		"mp3 cut short":  {"a.mp3", []string{"-c:a", "libmp3lame"}, cut},
		"mp3 one byte":   {"a.mp3", []string{"-c:a", "libmp3lame"}, flip},
		"flac cut short": {"a.flac", []string{"-c:a", "flac"}, cut},
		"flac one byte":  {"a.flac", []string{"-c:a", "flac"}, flip},
		"wav one byte":   {"a.wav", []string{"-c:a", "pcm_s16le"}, flip},
		"ogg cut short":  {"a.ogg", oggVorbis, cut},
		"opus one byte":  {"a.opus", []string{"-c:a", "libopus"}, flip},
		"emptied":        {"a.m4b", m4b, func(p string) error { return os.Truncate(p, 0) }},
	} {
		t.Run(name, func(t *testing.T) {
			path := noiseFile(t, tc.file, tc.codec...)
			before, err := os.ReadFile(path)
			require.NoError(t, err)
			_, _, err = WriteTagsSafe(path, tc.write, WriteTagsSafeOptions{KeepBackup: true})
			require.ErrorIs(t, err, ErrAudioChanged)
			requireUntouched(t, path, before)
		})
	}
}

// A file an earlier interrupted write damaged opens and shows its tags, so
// tagging it again used to succeed and hide the damage.
func TestWriteTagsSafe_RefusesAFileThatIsAlreadyDamaged(t *testing.T) {
	path := noiseFile(t, "a.m4b", "-c:a", "aac", "-movflags", "+faststart", "-f", "ipod")
	require.NoError(t, growStopped(992, 100_000)(path))
	_, err := taglib.ReadTags(path)
	require.NoError(t, err, "the damage must be the kind a tag read does not notice")
	before, err := os.ReadFile(path)
	require.NoError(t, err)

	called := false
	_, _, err = WriteTagsSafe(path, func(string) error { called = true; return nil }, WriteTagsSafeOptions{KeepBackup: true})
	require.ErrorIs(t, err, ErrAudioDamaged)
	require.False(t, called)
	requireUntouched(t, path, before)
}

// A file missing only the end of its last chunk still plays and can be tagged.
func TestWriteTagsSafe_TagsAFileMissingItsLastBytes(t *testing.T) {
	path := noiseFile(t, "a.m4b", "-c:a", "aac", "-movflags", "+faststart", "-f", "ipod")
	fi, err := os.Stat(path)
	require.NoError(t, err)
	require.NoError(t, os.Truncate(path, fi.Size()-20))
	_, _, err = WriteTagsSafe(path, bigTag, WriteTagsSafeOptions{})
	require.NoError(t, err)
}

// The copy must be on disk before it takes the original's name; a filesystem
// that allocates late reports a full disk only then.
func TestWriteTagsSafe_RefusesACopyThatDoesNotSync(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.m4b")
	require.NoError(t, os.WriteFile(path, []byte("original"), 0o600))
	full := errors.New("no space left on device")
	wrote := false
	prev := syncFile
	t.Cleanup(func() { syncFile = prev })
	syncFile = func(f *os.File) error {
		if wrote {
			return full
		}
		return prev(f)
	}
	_, _, err := WriteTagsSafe(path, func(p string) error {
		wrote = true
		return os.WriteFile(p, []byte("tagged"), 0o600)
	}, WriteTagsSafeOptions{})
	require.ErrorIs(t, err, full)
	requireUntouched(t, path, []byte("original"))
}
