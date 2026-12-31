// file: internal/audioutil/id3frames_test.go
// guid: 620a5771-7361-4b82-87af-1f0c6487968c

package audioutil

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func safe4(n int) []byte {
	return []byte{byte(n >> 21), byte(n >> 14 & 127), byte(n >> 7 & 127), byte(n & 127)}
}

func plain4(n int) []byte { return binary.BigEndian.AppendUint32(nil, uint32(n)) }

func frame3(id string, flag byte, body string) []byte {
	return append(append(append([]byte(id), plain4(len(body))...), flag, 0), body...)
}

func frame4(id string, size func(int) []byte, flag byte, body string) []byte {
	return append(append(append([]byte(id), size(len(body))...), flag, 0), body...)
}

func tagBytes(version, flags byte, body ...[]byte) []byte {
	b := bytes.Join(body, nil)
	return append(append([]byte{'I', 'D', '3', version, 0, flags}, safe4(len(b))...), b...)
}

func TestPrepareID3(t *testing.T) {
	audio := []byte{0xFF, 0xFB, 0xC0, 0xC0}
	long := strings.Repeat("x", 300)
	pad := make([]byte, 20)
	riff := func(form string, order binary.AppendByteOrder, name string, tag []byte) []byte {
		b := append([]byte(form[:4]+"\x00\x00\x00\x00"+form[4:]), order.AppendUint32([]byte("data"), 3)...)
		b = append(b, 1, 2, 3, 0) // chunks start on an even byte
		return append(order.AppendUint32(append(b, name...), uint32(len(tag))), tag...)
	}
	v3 := func(a, b byte) []byte {
		return tagBytes(3, 0, frame3("TPE1", a, long), frame3("TLEN", b, "\x005000"), pad)
	}
	v4 := func(size func(int) []byte, a, b byte) []byte {
		return tagBytes(4, 0, frame4("TPE1", size, a, long), frame4("TLEN", size, b, "\x005000"), pad)
	}
	extra3, extra4 := append(plain4(6), make([]byte, 6)...), append(safe4(6), 1, 0)
	escaped := append(append([]byte("TPE1\x00\x00\x00\xFF\xC0\x00"), strings.Repeat("x", 253)...), 0xFF, 0, 0)
	plain := frame3("TPE1", 0x40, strings.Repeat("x", 253)+"\xFF\x00")
	same := func(b []byte) [2][]byte { return [2][]byte{b, b} }

	for name, c := range map[string][2][]byte{
		"v2.3":                         {v3(0xC0, 0x80), v3(0x40, 0)},
		"v2.3 without the flag":        same(v3(0x40, 0)),
		"v2.4":                         {v4(safe4, 0x60, 0x40), v4(safe4, 0x20, 0)},
		"v2.4 with iTunes sizes":       {v4(plain4, 0x60, 0x40), v4(plain4, 0x20, 0)},
		"v2.3 unsynchronised":          {tagBytes(3, 0x80, escaped, pad), tagBytes(3, 0, plain, []byte{0}, pad)},
		"v2.3 unsynchronised, no flag": same(tagBytes(3, 0x80, frame3("TPE1", 0, "a\xFF\x00\x00"), pad)),
		"v2.3 with an extra header":    {tagBytes(3, 0x40, extra3, frame3("TPE1", 0, "a")), tagBytes(3, 0, frame3("TPE1", 0, "a"), make([]byte, 10))},
		"v2.4 with an extra header":    {tagBytes(4, 0x40, extra4, frame4("TPE1", safe4, 0x40, "a")), tagBytes(4, 0x40, extra4, frame4("TPE1", safe4, 0, "a"))},
		"an empty frame":               {tagBytes(3, 0, frame3("TPE2", 0, ""), frame3("TPE1", 0, "a"), pad), tagBytes(3, 0, frame3("TPE1", 0, "a"), make([]byte, 10), pad)},
		"a comment without text":       {tagBytes(3, 0, frame3("COMM", 0, "\x00eng\x00"), frame3("COMM", 0, "\x00eng\x00a"), pad), tagBytes(3, 0, frame3("COMM", 0, "\x00eng\x00a"), make([]byte, 15), pad)},
		"hidden frames":                {tagBytes(3, 0, frame3("IPLS", 0, "a"), frame3("RVAD", 0, "b")), tagBytes(3, 0, frame3("X0PL", 0, "a"), frame3("X0RV", 0, "b"))},
		"v2.2":                         same(tagBytes(2, 0, []byte("TP1\x00\x00\x04\xC0\xC0xx"))),
		"a frame past the end":         same(tagBytes(3, 0, append([]byte("TPE1\x7F\xFF\xFF\xFF\x80\x00"), pad...))),
		"an extra header past the end": same(tagBytes(3, 0x40, plain4(-1), pad)),
		"no tag":                       same(bytes.Repeat(audio, 10)),
		"empty":                        same(nil),
		"wav":                          {riff("RIFFWAVE", binary.LittleEndian, "id3 ", v3(0xC0, 0)), riff("RIFFWAVE", binary.LittleEndian, "id3 ", v3(0x40, 0))},
		"aiff":                         {riff("FORMAIFF", binary.BigEndian, "ID3 ", v3(0xC0, 0)), riff("FORMAIFF", binary.BigEndian, "ID3 ", v3(0x40, 0))},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "a")
			require.NoError(t, os.WriteFile(path, append(bytes.Clone(c[0]), audio...), 0o600))
			require.NoError(t, PrepareID3(path, false))
			got, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, append(bytes.Clone(c[1]), audio...), got)
		})
	}
}

func TestID3Frames(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a")
	write := func(tag []byte) {
		t.Helper()
		require.NoError(t, os.WriteFile(path, tag, 0o600))
	}
	ids := func() []string {
		t.Helper()
		got, err := ID3Frames(path)
		require.NoError(t, err)
		return got
	}
	write(tagBytes(3, 0, frame3("TYER", 0, "\x002008"), frame3("TDAT", 0, "\x000103"), frame3("IPLS", 0, "\x00a"), frame3("TPE2", 0, "\x00\x00"), frame3("PRIV", 0, "b"), frame3("PRIV", 0, "c")))
	require.Equal(t, []string{"TDRC", "TIPL", "PRIV"}, ids())
	require.NoError(t, PrepareID3(path, false))
	require.Equal(t, []string{"TDRC", "X0PL", "PRIV"}, ids())
	require.NoError(t, RestoreID3(path))
	require.Equal(t, []string{"TDRC", "TIPL", "PRIV"}, ids())
	write(tagBytes(2, 0, []byte("TP1\x00\x00\x02\x00aRVA\x00\x00\x01b")))
	require.Equal(t, []string{"TPE1"}, ids())
	write([]byte("no tag at all"))
	require.Empty(t, ids())
}

// A frame of nothing is no loss; one that holds anything, or cannot be read, is.
func TestID3FramesLeavesOutEmptyText(t *testing.T) {
	for name, c := range map[string]struct {
		id, body string
		holds    bool
	}{
		"comment without an end":          {"COMM", "\x00eng\x00", false},
		"comment":                         {"COMM", "\x00eng\x00\x00", false},
		"comment, spaces":                 {"COMM", "\x03eng\x00 ", false},
		"comment, only a description":     {"COMM", "\x00engnote\x00", false},
		"comment, UTF-16":                 {"COMM", "\x01eng\xFF\xFEa\x00\x00\x00\xFF\xFE", false},
		"comment with text":               {"COMM", "\x00eng\x00a", true},
		"comment with text, UTF-16":       {"COMM", "\x01eng\xFF\xFE\x00\x00\xFF\xFEa\x00", true},
		"comment, description not closed": {"COMM", "\x00enga", true},
		"comment cut off":                 {"COMM", "\x00en", true},
		"lyrics":                          {"USLT", "\x00eng\x00", false},
		"lyrics with text":                {"USLT", "\x00eng\x00a", true},
		"own field":                       {"TXXX", "\x00SERIES\x00", false},
		"own field, UTF-16BE":             {"TXXX", "\x02\x00S\x00\x00", false},
		"own field with text":             {"TXXX", "\x00SERIES\x00a", true},
		"own link":                        {"WXXX", "\x00site\x00", false},
		"own link with an address":        {"WXXX", "\x00\x00a", true},
		"title":                           {"TIT2", "\x00", false},
		"title with text":                 {"TIT2", "\x00a", true},
		"track 0/0":                       {"TRCK", "\x000/0", false},
		"track 0/0, UTF-16":               {"TRCK", "\x01\xFF\xFE0\x00/\x000\x00", false},
		"track 3/0":                       {"TRCK", "\x003/0", true},
		"track 0/12":                      {"TRCK", "\x000/12", true},
		"track 10":                        {"TRCK", "\x0010", true},
		"track A0":                        {"TRCK", "\x00A0", true},
		"disc 0/0":                        {"TPOS", "\x000/0", false},
		"disc 1/0":                        {"TPOS", "\x001/0", true},
		"year 0000":                       {"TDRC", "\x000000", false},
		"year 2000":                       {"TDRC", "\x002000", true},
		"title 0":                         {"TIT2", "\x000", true},
		"private data":                    {"PRIV", "\x00", true},
	} {
		t.Run(name, func(t *testing.T) {
			var want []string
			if c.holds {
				want = []string{c.id}
			}
			for _, tag := range [][]byte{tagBytes(3, 0, frame3(c.id, 0, c.body)), tagBytes(4, 0, frame4(c.id, safe4, 0, c.body))} {
				path := filepath.Join(t.TempDir(), "a")
				require.NoError(t, os.WriteFile(path, tag, 0o600))
				got, err := ID3Frames(path)
				require.NoError(t, err)
				require.Equal(t, want, got)
			}
		})
	}

	path := filepath.Join(t.TempDir(), "a")
	packed := frame3("COMM", 0, "\x00eng\x00")
	packed[9] = 0x80 // compressed
	require.NoError(t, os.WriteFile(path, tagBytes(3, 0, packed), 0o600))
	got, err := ID3Frames(path)
	require.NoError(t, err)
	require.Equal(t, []string{"COMM"}, got)
	require.NoError(t, os.WriteFile(path, tagBytes(2, 0, []byte("COM\x00\x00\x05\x00eng\x00ULT\x00\x00\x06\x00eng\x00a")), 0o600))
	got, err = ID3Frames(path)
	require.NoError(t, err)
	require.Equal(t, []string{"USLT"}, got)
}
