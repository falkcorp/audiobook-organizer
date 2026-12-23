// file: internal/fileops/audio_gap_test.go
// guid: 698a3f4d-f5bd-4163-aff7-45c43342eaf2

package fileops

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// piece is part of a test file: bytes to write, or, with none, a hole.
type piece struct {
	data []byte
	hole int64
}

func sparseFile(t *testing.T, name string, pieces ...piece) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	off := int64(0)
	for _, p := range pieces {
		if p.hole > 0 {
			off += p.hole
			continue
		}
		if _, err := f.WriteAt(p.data, off); err != nil {
			t.Fatal(err)
		}
		off += int64(len(p.data))
	}
	if err := f.Truncate(off); err != nil {
		t.Fatal(err)
	}
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
	return path
}

func needHoles(t *testing.T) {
	t.Helper()
	path := sparseFile(t, "probe", piece{hole: 4 << 20}, piece{data: []byte("x")})
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if off, size, err := nextHole(f, 0, 4<<20); err != nil || off != 0 || size < 2<<20 {
		t.Skipf("the test folder's file system does not report holes (%d, %d, %v)", off, size, err)
	}
}

// mp3Frames is n bytes of 128 kbit/s MPEG-1 layer III frames, 417 bytes each.
func mp3Frames(n int) []byte {
	out := make([]byte, 0, n+417)
	for len(out) < n {
		frame := make([]byte, 417)
		for i := range frame {
			frame[i] = 0x55
		}
		copy(frame, []byte{0xFF, 0xFB, 0x90, 0x64})
		out = append(out, frame...)
	}
	return out
}

func id3v2(body int) []byte {
	return []byte{'I', 'D', '3', 4, 0, 0, byte(body >> 21 & 0x7F), byte(body >> 14 & 0x7F), byte(body >> 7 & 0x7F), byte(body & 0x7F)}
}

func atomHead(kind string, body int64) []byte {
	return append(binary.BigEndian.AppendUint32(nil, uint32(body+8)), kind...)
}

func noise(n int) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = byte(i%251) + 1
	}
	return out
}

func TestCheckNoGap(t *testing.T) {
	needHoles(t)
	ftyp := append(atomHead("ftyp", 8), "M4B \x00\x00\x00\x00"...)
	wav := append([]byte("RIFF\x00\x00\x00\x00WAVEdata"), 0, 0, 0x40, 0)
	const mib = 1 << 20
	for _, tc := range []struct {
		name   string
		pieces []piece
		gap    bool
	}{
		{"mp3 whole", []piece{{data: mp3Frames(3 * mib)}}, false},
		{"mp3 missing its middle", []piece{{data: mp3Frames(mib)}, {hole: 3 * mib}, {data: mp3Frames(mib)}}, true},
		{"mp3 missing its end", []piece{{data: mp3Frames(mib)}, {hole: 3 * mib}}, true},
		{"mp3 missing its start", []piece{{hole: 3 * mib}, {data: mp3Frames(mib)}}, true},
		{"mp3 missing a small piece at its start", []piece{{hole: mib / 2}, {data: mp3Frames(mib)}}, true},
		{"mp3 missing a small piece behind its tag", []piece{{data: id3v2(mib)}, {data: noise(mib)}, {hole: mib / 2}, {data: mp3Frames(mib)}}, true},
		{"mp3 missing one small piece", []piece{{data: mp3Frames(mib)}, {hole: mib / 2}, {data: mp3Frames(mib)}}, true},
		{"mp3 with small gaps only", []piece{{data: mp3Frames(mib)}, {hole: mib / 16}, {data: mp3Frames(mib)}, {hole: mib / 16}, {data: mp3Frames(mib)}}, false},
		{"mp3 with padding in its tag", []piece{{data: id3v2(4 * mib)}, {hole: 4 * mib}, {data: mp3Frames(mib)}}, false},
		{"m4b whole", []piece{{data: ftyp}, {data: atomHead("mdat", 2*mib)}, {data: noise(2 * mib)}}, false},
		{"m4b missing part of its audio", []piece{{data: ftyp}, {data: atomHead("mdat", 5*mib)}, {data: noise(mib)}, {hole: 3 * mib}, {data: noise(mib)}}, true},
		{"m4b missing its end, index included", []piece{{data: ftyp}, {data: atomHead("mdat", mib)}, {data: noise(mib)}, {hole: 3 * mib}}, true},
		{"m4b with free space", []piece{{data: ftyp}, {data: atomHead("free", 4*mib)}, {hole: 4 * mib}, {data: atomHead("mdat", mib)}, {data: noise(mib)}}, false},
		{"m4b with padding at its end", []piece{{data: ftyp}, {data: atomHead("moov", 8)}, {data: noise(8)}, {data: atomHead("mdat", mib)}, {data: noise(mib)}, {hole: 3 * mib}}, false},
		{"wav silence is zeros", []piece{{data: wav}, {hole: 4 * mib}}, false},
		{"nothing arrived at all", []piece{{hole: 4 * mib}}, true},
		{"empty", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckNoGap(sparseFile(t, "book", tc.pieces...))
			if tc.gap && !errors.Is(err, ErrAudioGap) {
				t.Fatalf("got %v, want ErrAudioGap", err)
			}
			if !tc.gap && err != nil {
				t.Fatalf("got %v, want no error", err)
			}
		})
	}
}

func TestCheckNoGapReportsAFileItCannotOpen(t *testing.T) {
	err := CheckNoGap(filepath.Join(t.TempDir(), "gone.mp3"))
	if err == nil || errors.Is(err, ErrAudioGap) {
		t.Fatalf("got %v, want a plain error", err)
	}
}
