// file: internal/audioutil/mp3joined.go
// guid: 6cd39e68-cbae-4dc9-b632-3b7ffd548e2a

package audioutil

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/falkcorp/mediacore/library"
)

// An MP3 has no container: a file made by joining several MP3s end to end keeps
// each part's own length header (Xing/Info/VBRI, in that part's first frame), and
// a reader that trusts the first one reports the length of part 1 only.
// mediainfo does exactly that. ffprobe notices, but then divides the file size by
// the FIRST frame's bitrate, which is wrong for any variable-bitrate file. Seen
// on prod 2026-12-22: a 14.3 h book read as 7.0 h.
//
// The opposite happens too: a piece cut from a longer recording, or a download
// that stopped early, keeps the whole recording's header, and both tools repeat
// it. Seen on prod 2026-12-23: a 31 min chapter read as 5.6 h.
//
// The header also records how many bytes it describes, so such a file is
// recognised from its first few KB: it holds far more, or far fewer, bytes than
// the header covers. Only those files are measured here, by walking their frame
// headers; every other file is left to mediainfo/ffprobe.

// mp3HeaderSlack is how many bytes more or fewer than the length header's own
// count are ordinary: trailing tags and padding. Beyond it the frames are
// counted. A file that only carries a large trailing tag is counted too and
// comes out right, so the value trades read time, not correctness.
const mp3HeaderSlack = 128 << 10

// mp3WalkCheckEvery is how many bytes are read between context checks.
const mp3WalkCheckEvery = 4 << 20

// mp3Frame is one parsed MPEG layer III frame header.
type mp3Frame struct {
	size     int // whole frame, header included
	samples  int
	rate     int
	sideInfo int // bytes between the header and a Xing/Info tag
}

var (
	mp3BitratesV1 = [16]int{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 0}
	mp3BitratesV2 = [16]int{0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160, 0}
	mp3RatesV1    = [4]int{44100, 48000, 32000, 0}
)

// parseMP3Frame parses a layer III frame header. ok is false for anything else,
// including the free-format bitrate, whose frame size the header does not say.
func parseMP3Frame(h []byte) (f mp3Frame, ok bool) {
	if len(h) < 4 || h[0] != 0xFF || h[1]&0xE0 != 0xE0 || h[1]&0x06 != 0x02 {
		return f, false
	}
	rate := mp3RatesV1[h[2]>>2&3]
	kbps, coeff := 0, 0
	mono := h[3]>>6 == 3
	switch h[1] >> 3 & 3 {
	case 3: // MPEG-1
		kbps, coeff, f.samples, f.sideInfo = mp3BitratesV1[h[2]>>4], 144, 1152, 32
		if mono {
			f.sideInfo = 17
		}
	case 2, 0: // MPEG-2, MPEG-2.5
		kbps, coeff, f.samples, f.sideInfo = mp3BitratesV2[h[2]>>4], 72, 576, 17
		if mono {
			f.sideInfo = 9
		}
		rate /= 2
		if h[1]>>3&3 == 0 {
			rate /= 2
		}
	default:
		return f, false
	}
	if rate == 0 || kbps == 0 {
		return f, false
	}
	f.rate = rate
	f.size = coeff*kbps*1000/rate + int(h[2]>>1&1)
	return f, true
}

// lengthHeader reports whether frame (a whole frame) is a Xing/Info/VBRI length
// header, which holds no audio, and the byte count it records (0 when it records
// none).
func (f mp3Frame) lengthHeader(frame []byte) (bytes int64, is bool) {
	if at := 4 + f.sideInfo; len(frame) >= at+8 {
		if tag := string(frame[at : at+4]); tag == "Xing" || tag == "Info" {
			flags := binary.BigEndian.Uint32(frame[at+4:])
			at += 8
			if flags&1 != 0 { // frame count comes first
				at += 4
			}
			if flags&2 != 0 && len(frame) >= at+4 {
				return int64(binary.BigEndian.Uint32(frame[at:])), true
			}
			return 0, true
		}
	}
	if at := 4 + 32; len(frame) >= at+14 && string(frame[at:at+4]) == "VBRI" { // fixed offset in every mode
		return int64(binary.BigEndian.Uint32(frame[at+10:])), true
	}
	return 0, false
}

// id3v2Size is the whole size of the ID3v2 tag starting at h, 0 when there is none.
func id3v2Size(h []byte) int {
	if len(h) < 10 || string(h[:3]) != "ID3" || (h[6]|h[7]|h[8]|h[9])&0x80 != 0 {
		return 0
	}
	n := 10 + (int(h[6])<<21 | int(h[7])<<14 | int(h[8])<<7 | int(h[9]))
	if h[5]&0x10 != 0 { // footer
		n += 10
	}
	return n
}

// MiscountedMP3Duration measures filePath when its length header describes
// clearly more or less audio than it holds: several MP3s joined end to end, or a
// piece of a longer one. miscounted is false, with a nil error, for every other file, including one that
// cannot be opened: the ordinary probe then reports that in its own words. An
// error with miscounted true means the file could not be measured; the caller must not fall back to a reader known to be wrong about it.
func MiscountedMP3Duration(ctx context.Context, filePath string) (secs float64, miscounted bool, err error) {
	if !strings.EqualFold(filepath.Ext(filePath), ".mp3") {
		return 0, false, nil
	}
	clean, err := library.CleanAbsolutePath(filePath)
	if err != nil {
		return 0, false, nil
	}
	fh, err := os.Open(clean)
	if err != nil {
		return 0, false, nil
	}
	defer fh.Close()
	st, err := fh.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return 0, false, nil
	}
	if miscounted, err = mp3HeaderIsOff(fh, st.Size()); err != nil || !miscounted {
		return 0, false, nil
	}
	if _, err = fh.Seek(0, io.SeekStart); err != nil {
		return 0, true, fmt.Errorf("count mp3 frames of %s: %w", filePath, err)
	}
	secs, err = walkMP3Duration(ctx, fh)
	if err != nil {
		return 0, true, fmt.Errorf("count mp3 frames of %s: %w", filePath, err)
	}
	return secs, true, nil
}

// mp3HeaderIsOff reports whether the file's first length header covers clearly
// less, or clearly more, audio than the file holds. A file with no length header, or one that
// records no byte count, is not judged.
func mp3HeaderIsOff(r *os.File, size int64) (bool, error) {
	head := make([]byte, 4096)
	var start int64
	for range 4 { // more than one leading tag is rare but legal
		if _, err := r.Seek(start, io.SeekStart); err != nil {
			return false, err
		}
		n, err := io.ReadFull(r, head)
		if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
			return false, err
		}
		if tag := id3v2Size(head[:n]); tag > 0 {
			start += int64(tag)
			continue
		}
		// Padding can sit between the tag and the first frame.
		for i := 0; i+4 <= n; i++ {
			f, ok := parseMP3Frame(head[i:n])
			if !ok {
				continue
			}
			covered, is := f.lengthHeader(head[i:min(n, i+f.size)])
			if !is {
				continue
			}
			extra := size - start - int64(i) - covered
			return covered > 0 && (extra > mp3HeaderSlack || extra < -mp3HeaderSlack), nil
		}
		return false, nil
	}
	return false, nil
}

// walkMP3Duration adds up the length of every audio frame in r. Length headers
// are skipped (no audio), ID3v2 tags between parts are stepped over, and after
// anything else unrecognised it looks for the next pair of consecutive frames,
// so tag bytes that resemble one frame header are not counted.
func walkMP3Duration(ctx context.Context, r io.Reader) (float64, error) {
	br := bufio.NewReaderSize(r, 1<<20)
	samples := map[int]int64{} // by sample rate: parts may differ
	synced := false
	sinceCheck := 0
	skip := func(n int) error {
		sinceCheck += n
		if sinceCheck >= mp3WalkCheckEvery {
			sinceCheck = 0
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		_, err := br.Discard(n)
		return err
	}
	for {
		h, err := br.Peek(10)
		if len(h) < 4 {
			if err != nil && !errors.Is(err, io.EOF) {
				return 0, err
			}
			break
		}
		if n := id3v2Size(h); n > 0 {
			synced = false
			if err := skip(n); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				return 0, err
			}
			continue
		}
		f, ok := parseMP3Frame(h)
		if ok && !synced {
			next, perr := br.Peek(f.size + 4)
			if perr != nil && !errors.Is(perr, io.EOF) {
				return 0, perr
			}
			if len(next) == f.size+4 {
				_, ok = parseMP3Frame(next[f.size:])
			} else {
				ok = false
			}
		}
		if !ok {
			synced = false
			if err := skip(1); err != nil {
				return 0, err
			}
			continue
		}
		synced = true
		frame, perr := br.Peek(f.size)
		if perr != nil && !errors.Is(perr, io.EOF) {
			return 0, perr
		}
		if len(frame) < f.size { // cut short: not playable
			break
		}
		if _, is := f.lengthHeader(frame); !is {
			samples[f.rate] += int64(f.samples)
		}
		if err := skip(f.size); err != nil {
			return 0, err
		}
	}
	var secs float64
	for rate, n := range samples {
		secs += float64(n) / float64(rate)
	}
	if secs <= 0 {
		return 0, errors.New("no audio frames found")
	}
	return secs, nil
}
