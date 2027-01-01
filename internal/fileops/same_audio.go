// file: internal/fileops/same_audio.go
// guid: 649d3b1e-6266-4969-9afb-adf679e430ac

package fileops

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
)

// SameAudio returns nil when the two files hold the same audio, whatever their
// tags say, and an error when they do not or when that cannot be told (a
// container audioIntact does not know). It reads all the audio of both.
//
// Two MP4 files may hold the same audio in another layout: a tool such as
// ffmpeg that copies the sound into a new file writes its own dates, track
// names, chunk sizes and bit rate fields. audioIntact rightly calls that a
// change, because a tag write does none of it. Here the sound itself decides;
// see mp4SameSound.
func SameAudio(a, b string) error {
	err := audioIntact(a, b)
	if !errors.Is(err, ErrAudioChanged) {
		return err
	}
	fa, openErr := openAudio(a)
	if openErr != nil {
		return openErr
	}
	defer fa.Close()
	fb, openErr := openAudio(b)
	if openErr != nil {
		return openErr
	}
	defer fb.Close()
	for _, f := range []*audioFile{fa, fb} {
		kind, sniffErr := sniffAudio(f)
		if sniffErr != nil {
			return sniffErr
		}
		if kind != audioMP4 {
			return err
		}
	}
	return mp4SameSound(fa, fb)
}

// maxEditShift is how far apart two files may start or stop playing the same
// frames, in seconds. An encoder puts some 20 to 60 ms of silence in front of
// the sound, and only some tools write the edit that skips it.
const maxEditShift = 0.1

// mp4SameSound compares the one sound track of two MP4 files as a player sees
// it: the decoder's settings, the length of every frame, the part that is
// played (within maxEditShift), and every byte of every frame, found through
// each file's own index. Chapters, covers, names and dates are not compared.
func mp4SameSound(a, b *audioFile) error {
	sa, err := readMP4Sound(a)
	if err != nil {
		return fmt.Errorf("%w: first file: %w", ErrAudioChanged, err)
	}
	sb, err := readMP4Sound(b)
	if err != nil {
		return fmt.Errorf("%w: second file: %w", ErrAudioChanged, err)
	}
	switch {
	case !bytes.Equal(sa.codec, sb.codec):
		return fmt.Errorf("%w: the decoder settings differ", ErrAudioChanged)
	case sa.timescale != sb.timescale:
		return fmt.Errorf("%w: the sound's time scale is %d and %d", ErrAudioChanged, sa.timescale, sb.timescale)
	case !bytes.Equal(sa.times, sb.times):
		return fmt.Errorf("%w: the lengths of the frames differ", ErrAudioChanged)
	case !bytes.Equal(sa.sizes, sb.sizes):
		return fmt.Errorf("%w: the sizes of the frames differ", ErrAudioChanged)
	case math.Abs(sa.start-sb.start) > maxEditShift || math.Abs(sa.end-sb.end) > maxEditShift:
		return fmt.Errorf("%w: one plays %.3f s to %.3f s of the sound, the other %.3f s to %.3f s",
			ErrAudioChanged, sa.start, sa.end, sb.start, sb.end)
	}
	return sameRuns(a, b, sa.runs, sb.runs)
}

// mp4Sound is the sound track of an MP4 file.
type mp4Sound struct {
	codec      []byte // what the decoder needs to know
	timescale  uint32
	times      []byte  // stts and ctts
	sizes      []byte  // stsz
	start, end float64 // the part that is played, in seconds
	runs       []span  // the frames in playing order, neighbours joined
}

func readMP4Sound(f *audioFile) (*mp4Sound, error) {
	atoms, err := mp4Atoms(f)
	if err != nil {
		return nil, err
	}
	moov, data := splitMP4(atoms)
	if len(moov) != 1 || moov[0].size > maxMoov {
		return nil, errors.New("no single usable moov atom")
	}
	for _, at := range data {
		if at.kind == "moof" {
			return nil, errors.New("the file is fragmented")
		}
	}
	buf, err := f.at(moov[0].off, int(moov[0].size))
	if err != nil {
		return nil, err
	}
	_, header, size := mp4Header(buf, int64(len(buf)))
	if size != moov[0].size {
		return nil, errors.New("moov atom is cut short")
	}
	movie := buf[header:]

	var sound []byte
	err = eachMP4Child(movie, func(kind string, _, body []byte) error {
		if kind != "trak" {
			return nil
		}
		hdlr, err := mp4Child(body, "mdia", "hdlr")
		if err != nil {
			return err
		}
		if len(hdlr) < 12 || string(hdlr[8:12]) != "soun" {
			return nil
		}
		if sound != nil {
			return errors.New("the file has several sound tracks")
		}
		sound = body
		return nil
	})
	if err != nil {
		return nil, err
	}
	if sound == nil {
		return nil, errors.New("the file has no sound track")
	}
	return parseMP4Sound(f, movie, sound, data)
}

func parseMP4Sound(f *audioFile, movie, trak []byte, data []mp4Atom) (*mp4Sound, error) {
	var s mp4Sound
	var err error
	get := func(body []byte, path ...string) []byte {
		if err != nil {
			return nil
		}
		var out []byte
		out, err = mp4Child(body, path...)
		return out
	}
	mvhd, mdhd := get(movie, "mvhd"), get(trak, "mdia", "mdhd")
	elst := get(trak, "edts", "elst")
	stbl := get(trak, "mdia", "minf", "stbl")
	stsd, stts, ctts := get(stbl, "stsd"), get(stbl, "stts"), get(stbl, "ctts")
	stsz, stsc := get(stbl, "stsz"), get(stbl, "stsc")
	stco, co64 := get(stbl, "stco"), get(stbl, "co64")
	if err != nil {
		return nil, err
	}

	if s.codec, err = mp4Codec(stsd); err != nil {
		return nil, err
	}
	if s.timescale, err = mp4Timescale(mdhd); err != nil {
		return nil, err
	}
	movieScale, err := mp4Timescale(mvhd)
	if err != nil {
		return nil, err
	}
	s.times = append(append(append([]byte{}, stts...), "ctts"...), ctts...)
	s.sizes = stsz

	deltas, err := mp4Table(stts, 4, 8)
	if err != nil {
		return nil, err
	}
	var length float64
	for ; len(deltas) > 0; deltas = deltas[8:] {
		length += float64(binary.BigEndian.Uint32(deltas)) * float64(binary.BigEndian.Uint32(deltas[4:]))
	}
	if s.start, s.end, err = mp4Played(elst, length/float64(s.timescale), movieScale, s.timescale); err != nil {
		return nil, err
	}

	offsets, width := stco, int64(4)
	if co64 != nil {
		offsets, width = co64, 8
	}
	if s.runs, err = mp4Runs(stsz, stsc, offsets, width); err != nil {
		return nil, err
	}
	for _, r := range s.runs {
		if !insideMdat(data, r) {
			return nil, fmt.Errorf("the index points at %d, where the file has no audio", r.off)
		}
	}
	return &s, nil
}

func insideMdat(data []mp4Atom, r span) bool {
	for _, at := range data {
		if at.kind == "mdat" && r.off >= at.off && r.off+r.size <= at.off+at.size {
			return true
		}
	}
	return false
}

// mp4Child returns the contents of the atom at path below body, nil when there
// is none, and an error when there are several.
func mp4Child(body []byte, path ...string) ([]byte, error) {
	for _, want := range path {
		var found []byte
		n := 0
		if err := eachMP4Child(body, func(kind string, _, inner []byte) error {
			if kind == want {
				found = inner
				n++
			}
			return nil
		}); err != nil {
			return nil, err
		}
		if n > 1 {
			return nil, fmt.Errorf("%d %s atoms where one belongs", n, want)
		}
		if n == 0 {
			return nil, nil
		}
		body = found
	}
	return body, nil
}

// mp4Table returns the entries, width bytes each, of a table whose 32-bit count
// is at offset at.
func mp4Table(body []byte, at int, width int64) ([]byte, error) {
	if len(body) < at+4 {
		return nil, errors.New("a table of the sound track is missing or cut short")
	}
	n := int64(binary.BigEndian.Uint32(body[at:])) * width
	rest := body[at+4:]
	if n > int64(len(rest)) {
		return nil, errors.New("a table of the sound track is cut short")
	}
	return rest[:n], nil
}

// mp4Timescale reads the units per second from an mvhd or mdhd atom.
func mp4Timescale(body []byte) (uint32, error) {
	at := 12
	if len(body) > 0 && body[0] == 1 { // 64-bit dates
		at = 20
	}
	if len(body) < at+4 {
		return 0, errors.New("a time header is missing or cut short")
	}
	scale := binary.BigEndian.Uint32(body[at:])
	if scale == 0 {
		return 0, errors.New("a time scale is 0")
	}
	return scale, nil
}

// mp4Played reads which part of a sound of length seconds is played. Without an
// edit list that is all of it. A list of several edits, or one that delays or
// speeds up the sound, is not judged.
func mp4Played(elst []byte, length float64, movieScale, scale uint32) (start, end float64, err error) {
	if elst == nil {
		return 0, length, nil
	}
	width := int64(12)
	if len(elst) > 0 && elst[0] == 1 {
		width = 20
	}
	edits, err := mp4Table(elst, 4, width)
	if err != nil {
		return 0, 0, err
	}
	if len(edits) == 0 {
		return 0, length, nil
	}
	if int64(len(edits)) != width {
		return 0, 0, errors.New("the sound has several edits")
	}
	var duration uint64
	var media int64
	if width == 20 {
		duration, media = binary.BigEndian.Uint64(edits), int64(binary.BigEndian.Uint64(edits[8:]))
	} else {
		duration, media = uint64(binary.BigEndian.Uint32(edits)), int64(int32(binary.BigEndian.Uint32(edits[4:])))
	}
	if rate := binary.BigEndian.Uint32(edits[width-4:]); media < 0 || rate != 1<<16 {
		return 0, 0, errors.New("the sound is delayed or not played at its own speed")
	}
	start = float64(media) / float64(scale)
	end = length
	if duration != 0 {
		end = min(length, start+float64(duration)/float64(movieScale))
	}
	return start, end, nil
}

// mp4Codec returns what the decoder is given: for plain AAC and its kin the
// object type and the decoder's own configuration, which overrule the channel
// count and bit rates written around them, and for anything else the whole
// sample description.
func mp4Codec(stsd []byte) ([]byte, error) {
	if len(stsd) < 16 || binary.BigEndian.Uint32(stsd[4:]) != 1 {
		return nil, errors.New("the sound has no single sample description")
	}
	kind, header, size := mp4Header(stsd[8:], int64(len(stsd)-8))
	if size == 0 {
		return nil, errors.New("the sample description is cut short")
	}
	entry := stsd[8 : 8+size]
	body := entry[header:]
	// 28 bytes of fixed fields; version 0 has its atoms right behind them.
	if kind != "mp4a" || len(body) < 28 || binary.BigEndian.Uint16(body[8:]) != 0 {
		return entry, nil
	}
	esds, err := mp4Child(body[28:], "esds")
	if err != nil || len(esds) < 4 {
		return entry, nil
	}
	object, config, ok := decoderConfig(esds[4:])
	if !ok {
		return entry, nil
	}
	out := append([]byte("mp4a"), body[24:28]...) // the sample rate
	return append(append(out, object), config...), nil
}

// decoderConfig reads the object type and the decoder specific information from
// the ES descriptor d.
func decoderConfig(d []byte) (object byte, config []byte, ok bool) {
	es, ok := descriptor(d, 3)
	if !ok || len(es) < 3 {
		return 0, nil, false
	}
	flags := es[2]
	es = es[3:]
	if flags&0xE0 != 0 { // refers to other streams: not a plain file
		return 0, nil, false
	}
	dc, ok := descriptor(es, 4)
	if !ok || len(dc) < 13 {
		return 0, nil, false
	}
	config, ok = descriptor(dc[13:], 5)
	return dc[0], config, ok && len(config) > 0
}

// descriptor returns the contents of the MPEG-4 descriptor that starts d, when
// it has the given tag.
func descriptor(d []byte, tag byte) ([]byte, bool) {
	if len(d) < 2 || d[0] != tag {
		return nil, false
	}
	size := 0
	for i := 1; i < len(d) && i <= 4; i++ {
		size = size<<7 | int(d[i]&0x7F)
		if d[i]&0x80 == 0 {
			rest := d[i+1:]
			if size > len(rest) {
				return nil, false
			}
			return rest[:size], true
		}
	}
	return nil, false
}

// mp4Runs lists where the frames lie, in playing order, with frames that follow
// each other in the file joined.
func mp4Runs(stsz, stsc, offsets []byte, width int64) ([]span, error) {
	if len(stsz) < 12 {
		return nil, errors.New("the sound has no table of frame sizes")
	}
	fixed, frames := int64(binary.BigEndian.Uint32(stsz[4:])), int64(binary.BigEndian.Uint32(stsz[8:]))
	var sizes []byte
	var err error
	if fixed == 0 {
		if sizes, err = mp4Table(stsz, 8, 4); err != nil {
			return nil, err
		}
	}
	groups, err := mp4Table(stsc, 4, 12)
	if err != nil {
		return nil, err
	}
	chunks, err := mp4Table(offsets, 4, width)
	if err != nil {
		return nil, err
	}
	if len(groups) == 0 || binary.BigEndian.Uint32(groups) != 1 {
		return nil, errors.New("the table of chunks does not start at the first")
	}

	var runs []span
	perChunk, frame := int64(0), int64(0)
	for chunk := int64(1); len(chunks) > 0; chunk, chunks = chunk+1, chunks[width:] {
		if len(groups) > 0 && int64(binary.BigEndian.Uint32(groups)) == chunk {
			perChunk = int64(binary.BigEndian.Uint32(groups[4:]))
			groups = groups[12:]
		}
		if perChunk > frames-frame {
			return nil, errors.New("the chunks hold more frames than the sound has")
		}
		var off int64
		if width == 8 {
			off = int64(binary.BigEndian.Uint64(chunks))
		} else {
			off = int64(binary.BigEndian.Uint32(chunks))
		}
		size := fixed * perChunk
		for i := int64(0); fixed == 0 && i < perChunk; i++ {
			size += int64(binary.BigEndian.Uint32(sizes[(frame+i)*4:]))
		}
		frame += perChunk
		if n := len(runs); n > 0 && runs[n-1].off+runs[n-1].size == off {
			runs[n-1].size += size
		} else {
			runs = append(runs, span{off, size})
		}
	}
	if frame != frames || frames == 0 {
		return nil, fmt.Errorf("the chunks hold %d of the sound's %d frames", frame, frames)
	}
	return runs, nil
}

// runReader reads the runs of f one after the other.
type runReader struct {
	f    *audioFile
	runs []span
}

func (r *runReader) Read(p []byte) (int, error) {
	for len(r.runs) > 0 && r.runs[0].size == 0 {
		r.runs = r.runs[1:]
	}
	if len(r.runs) == 0 {
		return 0, io.EOF
	}
	run := &r.runs[0]
	n, err := r.f.ReadAt(p[:min(int64(len(p)), run.size)], run.off)
	run.off += int64(n)
	run.size -= int64(n)
	if n > 0 {
		return n, nil
	}
	if errors.Is(err, io.EOF) {
		err = io.ErrUnexpectedEOF // the index promised more
	}
	return 0, err
}

func sameRuns(a, b *audioFile, ra, rb []span) error {
	const chunk = 1 << 20
	readA := bufio.NewReaderSize(&runReader{a, ra}, chunk)
	readB := bufio.NewReaderSize(&runReader{b, rb}, chunk)
	bufA, bufB := make([]byte, chunk), make([]byte, chunk)
	for done := int64(0); ; done += chunk {
		na, errA := io.ReadFull(readA, bufA)
		nb, errB := io.ReadFull(readB, bufB)
		endA := errors.Is(errA, io.EOF) || errors.Is(errA, io.ErrUnexpectedEOF)
		endB := errors.Is(errB, io.EOF) || errors.Is(errB, io.ErrUnexpectedEOF)
		switch {
		case errA != nil && !endA:
			return fmt.Errorf("fileops: read the sound: %w", errA)
		case errB != nil && !endB:
			return fmt.Errorf("fileops: read the sound: %w", errB)
		case na != nb || !bytes.Equal(bufA[:na], bufB[:nb]):
			return fmt.Errorf("%w: the sound differs within the MiB at %d", ErrAudioChanged, done)
		case endA && endB:
			return nil
		}
	}
}
