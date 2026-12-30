// file: internal/fileops/audio_intact.go
// guid: 7ccd1d10-84fe-42b3-ac5a-a94cc5633269

package fileops

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
)

// ErrAudioChanged means a tag write altered the audio of the copy it was made
// on, so the copy was not published and the original is untouched.
var ErrAudioChanged = errors.New("tag write damaged the audio")

// ErrAudioDamaged means a file's audio is not where its index says it is, before
// any write: it was damaged earlier, and is left alone.
var ErrAudioDamaged = errors.New("the file's audio is already damaged")

// errAudioNotCheckable means the container is not one audioIntact understands.
var errAudioNotCheckable = errors.New("audio container not recognised")

// audioIntact reports whether tagged holds the same audio as original, in a
// place its own index points at. It returns nil when it does, an error wrapping
// ErrAudioChanged when it does not, and errAudioNotCheckable for a container it
// does not know.
//
// # Why a successful save is not enough
//
// TagLib does not look at the result of its writes (FileStream::writeBlock
// drops fwrite's return value), so a disk that fills up, or an I/O error,
// partway through a save still returns success. When the tag block grows, an
// MP4 save first moves everything behind it, a buffer at a time from the front,
// and only then corrects the chunk offsets. Stopped in between, the file has
// its first part moved, the rest in place and an index that still describes the
// old layout: it opens, shows the right length and tags, and plays nothing.
// Reading the tags back does not notice.
//
// The check reads all the audio of both files. A failed write can start and
// stop anywhere, so a sample could miss it; both files were read or written
// moments ago and are normally still cached.
func audioIntact(original, tagged string) error {
	a, err := openAudio(original)
	if err != nil {
		return err
	}
	defer a.Close()
	b, err := openAudio(tagged)
	if err != nil {
		return err
	}
	defer b.Close()

	kind, err := sniffAudio(a)
	if err != nil {
		return err
	}
	if kind == audioUnknown {
		return errAudioNotCheckable
	}
	after, err := sniffAudio(b)
	if err != nil {
		return err
	}
	if after != kind {
		return fmt.Errorf("%w: the container is no longer recognised", ErrAudioChanged)
	}
	switch kind {
	case audioMP4:
		return mp4Intact(a, b)
	case audioOgg:
		return oggIntact(a, b)
	default:
		sa, err := audioSpan(a, kind)
		if err != nil {
			// The original itself has no audio we can find: nothing to compare.
			return errAudioNotCheckable
		}
		sb, err := audioSpan(b, kind)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrAudioChanged, err)
		}
		return sameSpan(a, b, sa, sb, "audio")
	}
}

// SameAudio returns nil when the two files hold the same audio, whatever their
// tags say, and an error when they do not or when that cannot be told (a
// container audioIntact does not know). It reads all the audio of both.
func SameAudio(a, b string) error { return audioIntact(a, b) }

// CheckNotDamaged returns an error wrapping ErrAudioDamaged when path is an MP4
// file whose sound track points outside its audio, which is what an interrupted
// tag write leaves behind (see audioIntact). Tagging such a file again would
// move the audio a second time, give the damaged file a fresh date and hash,
// and tell nobody. It reads the headers and tables only, and returns nil for
// anything it cannot judge.
func CheckNotDamaged(path string) error {
	f, err := openAudio(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if kind, err := sniffAudio(f); err != nil || kind != audioMP4 {
		return err
	}
	atoms, err := mp4Atoms(f)
	if err != nil {
		return err
	}
	moov, data := splitMP4(atoms)
	if len(moov) != 1 {
		return nil
	}
	tracks, err := mp4Tracks(f, moov[0].span)
	if err != nil {
		return nil
	}
	for i, t := range tracks {
		if !t.sound {
			continue // a broken chapter or cover track still plays
		}
		for j, off := range t.chunks {
			if !slices.ContainsFunc(data, func(at mp4Atom) bool {
				return at.kind == "mdat" && off >= at.off && off < at.off+at.size
			}) {
				return fmt.Errorf("%w: chunk %d of %d in track %d should be at %d, where the file has no audio",
					ErrAudioDamaged, j+1, len(t.chunks), i+1, off)
			}
		}
	}
	return nil
}

// audioFile is an open file and its size.
type audioFile struct {
	*os.File
	size int64
}

func openAudio(path string) (*audioFile, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("fileops: open %s to check its audio: %w", path, err)
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("fileops: stat %s to check its audio: %w", path, err)
	}
	return &audioFile{File: f, size: fi.Size()}, nil
}

// at reads n bytes at off, fewer at the end of the file.
func (f *audioFile) at(off int64, n int) ([]byte, error) {
	buf := make([]byte, n)
	got, err := f.ReadAt(buf, off)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return buf[:got], nil
}

// span is a byte range of a file.
type span struct{ off, size int64 }

type audioKind int

const (
	audioUnknown audioKind = iota
	audioMP4
	audioMPEG
	audioFLAC
	audioWAV
	audioOgg
)

// sniffAudio names the container by its content: a library holds MP4 files
// called .mp3 and the other way round.
func sniffAudio(f *audioFile) (audioKind, error) {
	start, err := skipID3v2(f, 0)
	if err != nil {
		return audioUnknown, err
	}
	head, err := f.at(start, 12)
	if err != nil {
		return audioUnknown, err
	}
	switch {
	case len(head) >= 8 && string(head[4:8]) == "ftyp":
		return audioMP4, nil
	case bytes.HasPrefix(head, []byte("fLaC")):
		return audioFLAC, nil
	case bytes.HasPrefix(head, []byte("OggS")):
		return audioOgg, nil
	case len(head) >= 12 && string(head[:4]) == "RIFF" && string(head[8:12]) == "WAVE":
		return audioWAV, nil
	}
	if _, ok, err := mpegStart(f); err != nil {
		return audioUnknown, err
	} else if ok {
		return audioMPEG, nil
	}
	return audioUnknown, nil
}

// audioSpan is where the audio of a FLAC, WAV or MPEG file lies: everything a
// tag writer has no business changing.
func audioSpan(f *audioFile, kind audioKind) (span, error) {
	switch kind {
	case audioFLAC:
		off, err := skipID3v2(f, 0)
		if err != nil {
			return span{}, err
		}
		off += 4 // "fLaC"
		for {
			h, err := f.at(off, 4)
			if err != nil {
				return span{}, err
			}
			if len(h) < 4 {
				return span{}, errors.New("FLAC metadata runs past the end of the file")
			}
			off += 4 + int64(h[1])<<16 + int64(h[2])<<8 + int64(h[3])
			if h[0]&0x80 != 0 {
				return trimTrailingTags(f, off)
			}
		}
	case audioWAV:
		for off := int64(12); ; {
			h, err := f.at(off, 8)
			if err != nil {
				return span{}, err
			}
			if len(h) < 8 {
				return span{}, errors.New("WAV file has no data chunk")
			}
			size := int64(binary.LittleEndian.Uint32(h[4:]))
			if string(h[:4]) == "data" {
				return span{off + 8, min(size, f.size-off-8)}, nil
			}
			off += 8 + size + size&1
		}
	default:
		off, ok, err := mpegStart(f)
		if err != nil {
			return span{}, err
		}
		if !ok {
			return span{}, errors.New("no MPEG audio found")
		}
		return trimTrailingTags(f, off)
	}
}

// skipID3v2 returns the offset behind every ID3v2 tag that starts at off.
func skipID3v2(f *audioFile, off int64) (int64, error) {
	for {
		h, err := f.at(off, 10)
		if err != nil {
			return 0, err
		}
		if len(h) < 10 || string(h[:3]) != "ID3" || (h[6]|h[7]|h[8]|h[9])&0x80 != 0 {
			return off, nil
		}
		off += 10 + int64(h[6])<<21 + int64(h[7])<<14 + int64(h[8])<<7 + int64(h[9])
		if h[5]&0x10 != 0 { // footer
			off += 10
		}
	}
}

// trimTrailingTags is [off, end of file) without the ID3v1 and APE tags at the
// end, which a tag writer may add, drop or rewrite.
func trimTrailingTags(f *audioFile, off int64) (span, error) {
	end := f.size
	for {
		if t, err := f.at(max(end-128, 0), 3); err != nil {
			return span{}, err
		} else if end-128 >= off && string(t) == "TAG" {
			end -= 128
			continue
		}
		t, err := f.at(max(end-32, 0), 32)
		if err != nil {
			return span{}, err
		}
		if end-32 < off || len(t) < 32 || string(t[:8]) != "APETAGEX" {
			break
		}
		size := int64(binary.LittleEndian.Uint32(t[12:]))
		if binary.LittleEndian.Uint32(t[20:])&(1<<31) != 0 { // has a header too
			size += 32
		}
		if size < 32 || end-size < off {
			break
		}
		end -= size
	}
	if off > end {
		return span{}, errors.New("no audio behind the tags")
	}
	return span{off, end - off}, nil
}

// mpegScanLimit bounds the search for the first MPEG frame behind the tags.
const mpegScanLimit = 1 << 20

// mpegStart finds the first MPEG audio frame: a frame header followed, one
// frame length on, by another. Tags, padding and junk before it are skipped, so
// the answer does not depend on how a writer laid those out.
func mpegStart(f *audioFile) (int64, bool, error) {
	off := int64(0)
	for scanned := 0; scanned < mpegScanLimit; {
		var err error
		if off, err = skipID3v2(f, off); err != nil {
			return 0, false, err
		}
		buf, err := f.at(off, 64<<10)
		if err != nil {
			return 0, false, err
		}
		i := 0
		for ; i+10 <= len(buf); i++ {
			if n := mpegFrameLen(buf[i:]); n > 0 {
				next, err := f.at(off+int64(i+n), 4)
				if err != nil {
					return 0, false, err
				}
				if mpegFrameLen(next) > 0 {
					return off + int64(i), true, nil
				}
			}
			if i > 0 && string(buf[i:i+3]) == "ID3" {
				break
			}
		}
		if i == 0 {
			return 0, false, nil
		}
		off += int64(i)
		scanned += i
	}
	return 0, false, nil
}

var (
	mpeg1Bitrates = [4][15]int{ // by layer bits: reserved, III, II, I
		1: {0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320},
		2: {0, 32, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 384},
		3: {0, 32, 64, 96, 128, 160, 192, 224, 256, 288, 320, 352, 384, 416, 448},
	}
	mpeg2Bitrates = [4][15]int{
		1: {0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160},
		2: {0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160},
		3: {0, 32, 48, 56, 64, 80, 96, 112, 128, 144, 160, 176, 192, 224, 256},
	}
	mpegSampleRates = [3]int{44100, 48000, 32000}
)

// mpegFrameLen is the length of the MPEG audio frame whose header starts h, or
// 0 when h does not start with a usable header.
func mpegFrameLen(h []byte) int {
	if len(h) < 4 || h[0] != 0xFF || h[1]&0xE0 != 0xE0 {
		return 0
	}
	version, layer := h[1]>>3&3, h[1]>>1&3 // version 0: 2.5, 2: 2, 3: 1
	rate, freq := h[2]>>4, h[2]>>2&3
	if version == 1 || layer == 0 || rate == 0 || rate == 15 || freq == 3 {
		return 0
	}
	hz, kbps, samples := mpegSampleRates[freq], mpeg1Bitrates[layer][rate], 1152
	if version != 3 {
		kbps = mpeg2Bitrates[layer][rate]
		hz /= 2
		if version == 0 {
			hz /= 2
		}
		if layer == 1 {
			samples = 576
		}
	}
	pad := int(h[2] >> 1 & 1)
	if layer == 3 {
		return (12*kbps*1000/hz + pad) * 4
	}
	return samples/8*kbps*1000/hz + pad
}

// sameSpan compares a range of a with a range of b byte for byte.
func sameSpan(a, b *audioFile, sa, sb span, what string) error {
	if sa.size != sb.size {
		return fmt.Errorf("%w: the %s was %d bytes and is now %d", ErrAudioChanged, what, sa.size, sb.size)
	}
	bufA, bufB := make([]byte, 1<<20), make([]byte, 1<<20)
	for done := int64(0); done < sa.size; {
		n := int(min(int64(len(bufA)), sa.size-done))
		if _, err := a.ReadAt(bufA[:n], sa.off+done); err != nil {
			return fmt.Errorf("fileops: read original to check its audio: %w", err)
		}
		if _, err := b.ReadAt(bufB[:n], sb.off+done); err != nil {
			return fmt.Errorf("%w: cannot read the %s back: %w", ErrAudioChanged, what, err)
		}
		if !bytes.Equal(bufA[:n], bufB[:n]) {
			return fmt.Errorf("%w: the %s differs within the MiB at %d", ErrAudioChanged, what, done)
		}
		done += int64(n)
	}
	return nil
}

// --- MP4 ---

// mp4Atom is one top-level atom. A run of bytes that is not an atom (junk some
// tools leave behind the last one) is kept as an atom of kind "".
type mp4Atom struct {
	kind string
	span
}

// mp4Atoms walks the top level of f.
func mp4Atoms(f *audioFile) ([]mp4Atom, error) {
	var out []mp4Atom
	off, err := skipID3v2(f, 0)
	if err != nil {
		return nil, err
	}
	for off < f.size {
		h, err := f.at(off, 16)
		if err != nil {
			return nil, err
		}
		kind, _, size := mp4Header(h, f.size-off)
		if size == 0 {
			// An mdat atom cut short at the end of the file is still the audio.
			if len(h) >= 8 && string(h[4:8]) == "mdat" {
				kind = "mdat"
			}
			return append(out, mp4Atom{kind, span{off, f.size - off}}), nil
		}
		out = append(out, mp4Atom{kind, span{off, size}})
		off += size
	}
	return out, nil
}

// mp4Header reads an atom header from h, with room bytes left for the atom. A
// size of 0 returned means h does not start an atom that fits.
func mp4Header(h []byte, room int64) (kind string, header, size int64) {
	if len(h) < 8 {
		return "", 0, 0
	}
	kind, header, size = string(h[4:8]), 8, int64(binary.BigEndian.Uint32(h))
	switch size {
	case 0: // to the end
		size = room
	case 1:
		if len(h) < 16 {
			return "", 0, 0
		}
		header, size = 16, int64(binary.BigEndian.Uint64(h[8:]))
	}
	if size < header || size > room {
		return "", 0, 0
	}
	for _, c := range kind {
		if c == 0 {
			return "", 0, 0
		}
	}
	return kind, header, size
}

// mp4Intact checks that every atom but moov and the free space is unchanged,
// that the track tables are, and that each chunk offset moved exactly as far as
// the audio it points at.
//
// A fragmented file's moof atoms are only checked for size: a tag write may
// correct the base offsets inside them.
func mp4Intact(a, b *audioFile) error {
	atomsA, err := mp4Atoms(a)
	if err != nil {
		return err
	}
	atomsB, err := mp4Atoms(b)
	if err != nil {
		return err
	}
	moovA, dataA := splitMP4(atomsA)
	moovB, dataB := splitMP4(atomsB)
	if len(moovA) != 1 {
		return errAudioNotCheckable
	}
	if len(moovB) != 1 {
		return fmt.Errorf("%w: %d moov atoms after the write", ErrAudioChanged, len(moovB))
	}

	// The tables first: they are small, and a stopped write shows there too.
	tracksA, err := mp4Tracks(a, moovA[0].span)
	if err != nil {
		return errAudioNotCheckable
	}
	tracksB, err := mp4Tracks(b, moovB[0].span)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrAudioChanged, err)
	}
	if len(tracksA) != len(tracksB) {
		return fmt.Errorf("%w: %d tracks became %d", ErrAudioChanged, len(tracksA), len(tracksB))
	}
	if len(dataA) != len(dataB) {
		return fmt.Errorf("%w: the file had %d data atoms and has %d", ErrAudioChanged, len(dataA), len(dataB))
	}
	for i := range tracksA {
		if !bytes.Equal(tracksA[i].tables, tracksB[i].tables) {
			return fmt.Errorf("%w: the tables of track %d changed", ErrAudioChanged, i+1)
		}
		if len(tracksA[i].chunks) != len(tracksB[i].chunks) {
			return fmt.Errorf("%w: track %d had %d chunks and has %d", ErrAudioChanged, i+1, len(tracksA[i].chunks), len(tracksB[i].chunks))
		}
		for j, old := range tracksA[i].chunks {
			k := slices.IndexFunc(dataA, func(at mp4Atom) bool { return old >= at.off && old < at.off+at.size })
			if k < 0 {
				continue // pointed at no data before the write either
			}
			if want := old + dataB[k].off - dataA[k].off; tracksB[i].chunks[j] != want {
				return fmt.Errorf("%w: chunk %d of track %d is at %d but its index says %d",
					ErrAudioChanged, j+1, i+1, want, tracksB[i].chunks[j])
			}
		}
	}
	for i := range dataA {
		if dataA[i].kind != dataB[i].kind {
			return fmt.Errorf("%w: atom %q became %q", ErrAudioChanged, dataA[i].kind, dataB[i].kind)
		}
		if dataA[i].kind == "moof" {
			if dataA[i].size != dataB[i].size {
				return fmt.Errorf("%w: a moof atom changed size", ErrAudioChanged)
			}
			continue
		}
		if err := sameSpan(a, b, dataA[i].span, dataB[i].span, fmt.Sprintf("%q atom", dataA[i].kind)); err != nil {
			return err
		}
	}
	return nil
}

// splitMP4 separates the moov atoms from the ones a tag write must not change,
// leaving out free space.
func splitMP4(atoms []mp4Atom) (moov, data []mp4Atom) {
	for _, at := range atoms {
		switch at.kind {
		case "moov":
			moov = append(moov, at)
		case "free", "skip":
		default:
			data = append(data, at)
		}
	}
	return moov, data
}

// mp4Track is one trak atom: its bytes without the chunk offset table, and that
// table.
type mp4Track struct {
	tables []byte
	chunks []int64
	sound  bool
}

// maxMoov bounds the moov atom read into memory. A 100-hour book's is a few
// tens of MB.
const maxMoov = 512 << 20

func mp4Tracks(f *audioFile, moov span) ([]mp4Track, error) {
	if moov.size > maxMoov {
		return nil, fmt.Errorf("moov atom of %d bytes", moov.size)
	}
	buf, err := f.at(moov.off, int(moov.size))
	if err != nil {
		return nil, err
	}
	_, header, size := mp4Header(buf, int64(len(buf)))
	if size != moov.size {
		return nil, errors.New("moov atom is cut short")
	}
	var out []mp4Track
	err = eachMP4Child(buf[header:], func(kind string, atom, body []byte) error {
		if kind != "trak" {
			return nil
		}
		var t mp4Track
		if err := t.collect(body); err != nil {
			return err
		}
		out = append(out, t)
		return nil
	})
	return out, err
}

// collect gathers t from the children of a trak atom or a container inside it.
func (t *mp4Track) collect(body []byte) error {
	return eachMP4Child(body, func(kind string, atom, body []byte) error {
		switch kind {
		case "mdia", "minf", "stbl":
			t.tables = append(t.tables, kind...)
			return t.collect(body)
		case "stco", "co64":
			width := 4
			if kind == "co64" {
				width = 8
			}
			if len(body) < 8 {
				return fmt.Errorf("%s atom is cut short", kind)
			}
			n := int64(binary.BigEndian.Uint32(body[4:]))
			if n*int64(width) > int64(len(body)-8) {
				return fmt.Errorf("%s atom is cut short", kind)
			}
			for e := body[8:]; n > 0; n, e = n-1, e[width:] {
				if width == 4 {
					t.chunks = append(t.chunks, int64(binary.BigEndian.Uint32(e)))
				} else {
					t.chunks = append(t.chunks, int64(binary.BigEndian.Uint64(e)))
				}
			}
		default:
			if kind == "hdlr" && len(body) >= 12 && string(body[8:12]) == "soun" {
				t.sound = true
			}
			t.tables = append(t.tables, atom...)
		}
		return nil
	})
}

// eachMP4Child calls fn for each atom in body. Fewer than 8 bytes left over are
// ignored: QuickTime ends a container with a zero word.
func eachMP4Child(body []byte, fn func(kind string, atom, body []byte) error) error {
	for len(body) >= 8 {
		kind, header, size := mp4Header(body, int64(len(body)))
		if size == 0 {
			return errors.New("the moov atom does not add up")
		}
		if err := fn(kind, body[:size], body[header:size]); err != nil {
			return err
		}
		body = body[size:]
	}
	return nil
}

// --- Ogg ---

// oggIntact compares the packets of two Ogg files, all but the second of each
// stream, which is the comment header. A tag write repaginates and renumbers
// the pages, so the bytes of the pages themselves do change.
func oggIntact(a, b *audioFile) error {
	ra, rb := &oggReader{f: a}, &oggReader{f: b}
	for n := 0; ; n++ {
		pa, errA := ra.next()
		if errA != nil && !errors.Is(errA, io.EOF) {
			return errAudioNotCheckable
		}
		pb, errB := rb.next()
		if errB != nil && !errors.Is(errB, io.EOF) {
			return fmt.Errorf("%w: %v", ErrAudioChanged, errB)
		}
		if (errA == nil) != (errB == nil) {
			return fmt.Errorf("%w: the number of Ogg packets changed", ErrAudioChanged)
		}
		if errA != nil {
			return nil
		}
		if pa.stream != pb.stream || (pa.index != 1 && !bytes.Equal(pa.data, pb.data)) {
			return fmt.Errorf("%w: Ogg packet %d changed", ErrAudioChanged, n+1)
		}
	}
}

// oggPacket is a packet, its stream and its number within that stream.
type oggPacket struct {
	stream uint32
	index  int
	data   []byte
}

type oggReader struct {
	f     *audioFile
	off   int64
	ready []oggPacket
	part  map[uint32]*oggPacket // the unfinished packet of each stream
}

// next returns the next whole packet. A packet the file ends in the middle of
// is returned as it is.
func (r *oggReader) next() (oggPacket, error) {
	if r.part == nil {
		r.part = map[uint32]*oggPacket{}
	}
	for len(r.ready) == 0 {
		if r.off >= r.f.size {
			for s, p := range r.part {
				delete(r.part, s)
				if len(p.data) > 0 {
					return *p, nil
				}
			}
			return oggPacket{}, io.EOF
		}
		h, err := r.f.at(r.off, 27+255)
		if err != nil {
			return oggPacket{}, err
		}
		if len(h) < 27 || string(h[:4]) != "OggS" || len(h) < 27+int(h[26]) {
			return oggPacket{}, fmt.Errorf("no Ogg page at %d", r.off)
		}
		lacing := h[27 : 27+int(h[26])]
		size := 0
		for _, l := range lacing {
			size += int(l)
		}
		body, err := r.f.at(r.off+27+int64(len(lacing)), size)
		if err != nil {
			return oggPacket{}, err
		}
		if len(body) < size {
			return oggPacket{}, fmt.Errorf("the Ogg page at %d is cut short", r.off)
		}
		stream := binary.LittleEndian.Uint32(h[14:])
		p := r.part[stream]
		if p == nil {
			p = &oggPacket{stream: stream}
			r.part[stream] = p
		}
		for _, l := range lacing {
			p.data = append(p.data, body[:l]...)
			body = body[l:]
			if l < 255 {
				r.ready = append(r.ready, *p)
				p = &oggPacket{stream: stream, index: p.index + 1}
				r.part[stream] = p
			}
		}
		r.off += 27 + int64(len(lacing)) + int64(size)
	}
	p := r.ready[0]
	r.ready = r.ready[1:]
	return p, nil
}
