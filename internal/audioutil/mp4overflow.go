// file: internal/audioutil/mp4overflow.go
// guid: ebe2be09-b1f8-4114-a5f2-f7973ded1e38

package audioutil

import (
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"strings"

	"github.com/falkcorp/mediacore/library"
)

// An MP4 stores its length three times: in the movie header and each track
// header, counted in the movie's timescale, and in the track's own media header,
// counted in its sample rate. A writer that uses 32-bit headers with a fast movie
// timescale runs out of room: at 90,000 ticks a second they hold 13.3 hours. The
// movie and track headers of a longer book are then nonsense, and mediainfo
// reports the track header's. Seen on prod 2026-12-22: a 17.5 h book read as
// 4.3 h.
//
// Whether they overflowed is arithmetic, not a guess: the sample table gives the
// real length, and it either fits the 32-bit fields or it does not.
//
// The movie header is as long as the longest track, which need not be the sound:
// a book whose sound was cut short keeps its chapter track at full length. Seen on
// prod 2026-12-22: 9.8 h of sound under a 22.8 h movie header, which is what
// mediainfo and ffprobe report and no player plays.
//
// Only these two kinds of file are answered here; every other MP4, edit lists and
// all, is left to mediainfo/ffprobe.

// mp4SilentTailSec is how much longer than its sound a movie may be before the
// sound's length is used. Chapter tracks and edit lists run over by a second or two.
const mp4SilentTailSec = 60

// mp4MaxSTTS bounds the time-to-sample entries read. Audio needs one or two; a
// table larger than this is not a book's sound track.
const mp4MaxSTTS = 1 << 16

// mp4Box is one box: its type and the span of its payload.
type mp4Box struct {
	kind       string
	start, end int64
}

// mp4Boxes calls fn for every box between start and end until fn returns false or
// the bytes stop making sense.
func mp4Boxes(r *os.File, start, end int64, fn func(mp4Box) bool) {
	for start+8 <= end {
		var h [16]byte
		if _, err := r.ReadAt(h[:8], start); err != nil {
			return
		}
		size, head := int64(binary.BigEndian.Uint32(h[:])), int64(8)
		switch size {
		case 0: // to the end of the file
			size = end - start
		case 1:
			if _, err := r.ReadAt(h[8:], start+8); err != nil {
				return
			}
			size, head = int64(binary.BigEndian.Uint64(h[8:])), 16
		}
		if size < head || size > end-start {
			return
		}
		if !fn(mp4Box{string(h[4:8]), start + head, start + size}) {
			return
		}
		start += size
	}
}

// mp4Child returns the first box of parent reached by path.
func mp4Child(r *os.File, parent mp4Box, path ...string) (mp4Box, bool) {
	for _, kind := range path {
		found := false
		mp4Boxes(r, parent.start, parent.end, func(b mp4Box) bool {
			if b.kind == kind {
				parent, found = b, true
			}
			return !found
		})
		if !found {
			return mp4Box{}, false
		}
	}
	return parent, true
}

// mp4HeaderTime reads the timescale and duration (in ticks) of an mvhd or mdhd
// box and whether its duration field is 32 bits wide.
func mp4HeaderTime(r *os.File, b mp4Box) (timescale uint32, ticks uint64, narrow, ok bool) {
	var h [32]byte
	n := int64(20) // version and flags, two 32-bit dates, timescale, 32-bit duration
	if b.end-b.start < n {
		return 0, 0, false, false
	}
	if _, err := r.ReadAt(h[:n], b.start); err != nil {
		return 0, 0, false, false
	}
	if h[0] != 1 {
		timescale, ticks = binary.BigEndian.Uint32(h[12:]), uint64(binary.BigEndian.Uint32(h[16:]))
		return timescale, ticks, true, timescale > 0
	}
	n = 32 // the dates and the duration are 64 bits wide
	if b.end-b.start < n {
		return 0, 0, false, false
	}
	if _, err := r.ReadAt(h[:n], b.start); err != nil {
		return 0, 0, false, false
	}
	timescale, ticks = binary.BigEndian.Uint32(h[20:]), binary.BigEndian.Uint64(h[24:])
	return timescale, ticks, false, timescale > 0
}

// mp4SampleTicks adds up a time-to-sample table.
func mp4SampleTicks(r *os.File, stts mp4Box) (uint64, bool) {
	var h [8]byte
	if _, err := r.ReadAt(h[:], stts.start); err != nil {
		return 0, false
	}
	n := int64(binary.BigEndian.Uint32(h[4:]))
	if n == 0 || n > mp4MaxSTTS || stts.start+8+8*n > stts.end {
		return 0, false
	}
	buf := make([]byte, 8*n)
	if _, err := r.ReadAt(buf, stts.start+8); err != nil {
		return 0, false
	}
	var ticks uint64
	for ; len(buf) > 0; buf = buf[8:] {
		ticks += uint64(binary.BigEndian.Uint32(buf)) * uint64(binary.BigEndian.Uint32(buf[4:]))
	}
	return ticks, ticks > 0
}

// mp4SoundDuration returns the length of an MP4's sound, from its sample table,
// when the file's own headers do not say it: they are too small to hold it, or the
// movie runs on past the sound. ok is false for every other file, including one
// that cannot be read: the ordinary probe then answers.
func mp4SoundDuration(filePath string) (secs float64, ok bool) {
	switch strings.ToLower(filepath.Ext(filePath)) {
	case ".m4b", ".m4a", ".mp4":
	default:
		return 0, false
	}
	clean, err := library.CleanAbsolutePath(filePath)
	if err != nil {
		return 0, false
	}
	fh, err := os.Open(clean)
	if err != nil {
		return 0, false
	}
	defer fh.Close()
	st, err := fh.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return 0, false
	}
	moov, found := mp4Child(fh, mp4Box{end: st.Size()}, "moov")
	if !found {
		return 0, false
	}
	mvhd, found := mp4Child(fh, moov, "mvhd")
	if !found {
		return 0, false
	}
	movieScale, movieTicks, movieNarrow, found := mp4HeaderTime(fh, mvhd)
	if !found {
		return 0, false
	}
	if _, fragmented := mp4Child(fh, moov, "mvex"); fragmented {
		return 0, false // the sample tables here cover only part of the sound
	}
	unread := false
	mp4Boxes(fh, moov.start, moov.end, func(trak mp4Box) bool {
		if trak.kind != "trak" || !mp4IsSound(fh, trak) {
			return true
		}
		length, overflowed, read := mp4SoundTrack(fh, trak, movieScale, movieNarrow)
		unread = unread || !read
		ok = ok || overflowed
		secs = max(secs, length)
		return true
	})
	if unread || secs <= 0 {
		return 0, false
	}
	if ok || float64(movieTicks)/float64(movieScale)-secs > mp4SilentTailSec {
		return secs, true
	}
	return 0, false
}

// mp4IsSound reports whether trak is a sound track.
func mp4IsSound(r *os.File, trak mp4Box) bool {
	hdlr, ok := mp4Child(r, trak, "mdia", "hdlr")
	var handler [4]byte
	if !ok || hdlr.end-hdlr.start < 12 {
		return false
	}
	_, err := r.ReadAt(handler[:], hdlr.start+8)
	return err == nil && string(handler[:]) == "soun"
}

// mp4SoundTrack returns a sound track's length and whether a 32-bit field of the
// file is too small for it. ok is false when the track cannot be read.
func mp4SoundTrack(r *os.File, trak mp4Box, movieScale uint32, movieNarrow bool) (secs float64, overflowed, ok bool) {
	mdia, ok := mp4Child(r, trak, "mdia")
	if !ok {
		return 0, false, false
	}
	mdhd, ok := mp4Child(r, mdia, "mdhd")
	if !ok {
		return 0, false, false
	}
	scale, _, narrow, ok := mp4HeaderTime(r, mdhd)
	if !ok {
		return 0, false, false
	}
	stts, ok := mp4Child(r, mdia, "minf", "stbl", "stts")
	if !ok {
		return 0, false, false
	}
	ticks, ok := mp4SampleTicks(r, stts)
	if !ok {
		return 0, false, false
	}
	secs = float64(ticks) / float64(scale)
	return secs, (movieNarrow && secs*float64(movieScale) > math.MaxUint32) || (narrow && ticks > math.MaxUint32), true
}
