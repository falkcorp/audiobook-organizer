// file: internal/fileops/same_audio_test.go
// guid: 3c0c6f0e-5b7c-4d1b-9a52-6f6a0d1e8b47

package fileops

import (
	"bytes"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/testutil/tooltest"
	"github.com/stretchr/testify/require"
)

// remuxed copies the sound of src into a new file the way other tools do: other
// names and dates, the index in front.
func remuxed(t *testing.T, src string, args ...string) string {
	t.Helper()
	dst := filepath.Join(t.TempDir(), "copy.m4b")
	all := append([]string{"-v", "error", "-y", "-i", src, "-c", "copy", "-movflags", "+faststart",
		"-metadata:s:a", "language=eng", "-metadata:s:a", "handler_name=Other"}, args...)
	out, err := exec.Command(tooltest.Require(t, "ffmpeg"), append(all, "-f", "ipod", dst)...).CombinedOutput()
	require.NoError(t, err, string(out))
	return dst
}

// patchAtom changes the contents of the first atom called kind inside moov.
func patchAtom(t *testing.T, path, kind string, change func(body []byte)) {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	moov := bytes.Index(b, []byte("moov"))
	require.Positive(t, moov)
	at := bytes.Index(b[moov:], []byte(kind))
	require.Positive(t, at, kind)
	change(b[moov+at+4:])
	require.NoError(t, os.WriteFile(path, b, 0o600))
}

func TestSameAudio_AcceptsTheSameSoundInAnotherLayout(t *testing.T) {
	src := noiseFile(t, "a.m4b", "-c:a", "aac", "-f", "ipod")
	for name, change := range map[string]func(path string){
		"copied by another tool": func(string) {},
		"channel count beside the decoder settings": func(p string) {
			// 8 bytes of table, 8 of atom header, then the count at 16.
			patchAtom(t, p, "stsd", func(b []byte) { b[8+8+17] ^= 3 })
		},
		"no edit that skips the encoder's silence": func(p string) {
			patchAtom(t, p, "elst", func(b []byte) { binary.BigEndian.PutUint32(b[12:], 0) })
		},
	} {
		t.Run(name, func(t *testing.T) {
			dst := remuxed(t, src)
			change(dst)
			require.ErrorIs(t, audioIntact(src, dst), ErrAudioChanged, "the check of a tag write stays strict")
			require.NoError(t, SameAudio(src, dst))
			require.NoError(t, SameAudio(dst, src))
		})
	}
}

func TestSameAudio_RefusesOtherSound(t *testing.T) {
	src := noiseFile(t, "a.m4b", "-c:a", "aac", "-f", "ipod")
	for name, change := range map[string]func(path string){
		"one byte of the sound": func(p string) {
			b, err := os.ReadFile(p)
			require.NoError(t, err)
			b[len(b)*2/3] ^= 0x55
			require.NoError(t, os.WriteFile(p, b, 0o600))
		},
		"cut short": func(p string) {
			fi, err := os.Stat(p)
			require.NoError(t, err)
			require.NoError(t, os.Truncate(p, fi.Size()-100))
		},
		"frame length": func(p string) { patchAtom(t, p, "stts", func(b []byte) { b[15]++ }) },
		"time scale":   func(p string) { patchAtom(t, p, "mdhd", func(b []byte) { b[15]++ }) },
		"starts a second in": func(p string) {
			patchAtom(t, p, "elst", func(b []byte) { binary.BigEndian.PutUint32(b[12:], 44100) })
		},
		"stops early": func(p string) {
			patchAtom(t, p, "elst", func(b []byte) { binary.BigEndian.PutUint32(b[8:], 5000) })
		},
		"index pointing elsewhere": func(p string) {
			patchAtom(t, p, "stco", func(b []byte) {
				binary.BigEndian.PutUint32(b[8:], binary.BigEndian.Uint32(b[8:])+1)
			})
		},
		"decoder settings": func(p string) {
			// Tag 5 and its four-byte length precede the settings.
			patchAtom(t, p, "esds", func(b []byte) {
				i := bytes.Index(b[:64], []byte{5, 0x80, 0x80, 0x80})
				require.Positive(t, i)
				b[i+5] ^= 0x08
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			dst := remuxed(t, src)
			require.NoError(t, SameAudio(src, dst))
			change(dst)
			require.ErrorIs(t, SameAudio(src, dst), ErrAudioChanged)
			require.ErrorIs(t, SameAudio(dst, src), ErrAudioChanged)
		})
	}

	t.Run("a shorter copy", func(t *testing.T) {
		require.ErrorIs(t, SameAudio(src, remuxed(t, src, "-t", "15")), ErrAudioChanged)
	})
}

// Chunks of another size hold the same frames, so only the table that groups
// them differs.
func TestMP4Runs_AnotherGroupingGivesTheSameBytes(t *testing.T) {
	u32 := func(v ...uint32) []byte {
		var b []byte
		for _, n := range v {
			b = binary.BigEndian.AppendUint32(b, n)
		}
		return b
	}
	stsz := u32(0, 0, 5, 10, 20, 30, 40, 50)
	one, err := mp4Runs(stsz, u32(0, 1, 1, 5, 1), u32(0, 1, 100), 4)
	require.NoError(t, err)
	require.Equal(t, []span{{100, 150}}, one)
	// Two frames a chunk, then one; the second chunk lies apart.
	three, err := mp4Runs(stsz, u32(0, 2, 1, 2, 1, 3, 1, 1), u32(0, 3, 100, 500, 570), 4)
	require.NoError(t, err)
	require.Equal(t, []span{{100, 30}, {500, 120}}, three)

	_, err = mp4Runs(stsz, u32(0, 1, 1, 2, 1), u32(0, 2, 100, 500), 4)
	require.Error(t, err, "a frame that is in no chunk")
	_, err = mp4Runs(stsz, u32(0, 1, 1, 9, 1), u32(0, 1, 100), 4)
	require.Error(t, err, "more frames in the chunks than there are")
}
