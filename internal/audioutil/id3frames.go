// file: internal/audioutil/id3frames.go
// guid: 38ba09b6-0b0a-4c6d-b861-33e7e0ab12f6

package audioutil

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"slices"
)

// TagLib loses some ID3v2 frames when it saves a tag, whatever the save was for:
//
//   - every frame with the flag "discard when the tag is altered", those it knows
//     too. Some encoders set it on the artist;
//   - an involved people or musician credits list it cannot split into roles it
//     knows, as an old ID3v2.3 list often is;
//   - ID3v2.3 frames that ID3v2.4, which it writes, no longer has;
//   - every frame after an empty one, or after the extended header of an ID3v2.3
//     tag, because its reading ends there;
//   - a comment or lyrics beside one without text: it moves both to a TXXX frame.
//
// PrepareID3 changes a tag so that TagLib keeps them, and RestoreID3 gives the
// hidden ones their names back.

// hiddenFrames are the frames PrepareID3 hides, under a name TagLib does not
// know: it copies such a frame as it is.
var hiddenFrames = map[string]string{
	"IPLS": "X0PL", "TIPL": "X0PL", "TMCL": "X0CL", "TRDA": "X0RD", "RVAD": "X0RV", "EQUA": "X0EQ",
}

var shownFrames = map[string]string{
	"X0PL": "TIPL", "X0CL": "TMCL", "X0RD": "TRDA", "X0RV": "RVAD", "X0EQ": "EQUA",
}

// PrepareID3 changes the ID3v2 tag of the file at path so that a TagLib write
// keeps its frames. people is whether the write is about an involved people or
// musician credits list, which is not hidden then. A file without such a tag is
// left alone. Nothing outside the tag changes and the tag keeps its size.
//
// The caller passes a temporary copy of a library file, never the file itself,
// and calls RestoreID3 after the write.
func PrepareID3(path string, people bool) error {
	return editID3(path, func(t *id3Tag) {
		for i := range t.frames {
			f := &t.frames[i]
			switch t.version {
			case 3:
				f.raw[8] &^= 0x80
			case 4:
				f.raw[8] &^= 0x40
			}
			if to, ok := hiddenFrames[f.id]; ok && t.version > 2 && (!people || f.id == "TRDA" || f.id == "RVAD" || f.id == "EQUA") {
				copy(f.raw, to)
			}
		}
		t.frames = slices.DeleteFunc(t.frames, func(f id3Frame) bool {
			switch f.name(t.version) {
			case "COMM", "USLT":
				return !f.holdsData(t.version)
			}
			return len(f.raw) == id3FrameHeader(t.version)
		})
		if t.version == 3 { // TagLib writes none anyway
			t.extended, t.flags = nil, t.flags&^id3Extended
		}
	})
}

// RestoreID3 undoes PrepareID3's hiding. A list from ID3v2.3 or 2.2 gets its
// ID3v2.4 name, as TagLib would have given it.
func RestoreID3(path string) error {
	return editID3(path, func(t *id3Tag) {
		for _, f := range t.frames {
			if to, ok := shownFrames[f.id]; ok {
				copy(f.raw, to)
			}
		}
	})
}

// ID3Frames returns the ID3v2.4 names of the frames that hold something in the
// ID3v2 tag of the file at path, each once. It leaves out the few that have no
// place in an ID3v2.4 tag and are not worth keeping: the day and time that belong
// to a year TagLib joins them to, the size of the audio before the write, and
// frames of ID3v2.2 that nothing replaced.
func ID3Frames(path string) (ids []string, err error) {
	fh, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open for its ID3 frames: %w", err)
	}
	defer func() { err = errors.Join(err, fh.Close()) }()
	t, _, err := readID3(fh)
	if err != nil || t == nil {
		return nil, err
	}
	for _, f := range t.frames {
		if id := f.name(t.version); id != "" && !slices.Contains(ids, id) && f.holdsData(t.version) {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// ID3FrameKey is the property TagLib shows the frame id as, "" when it shows it
// as several or none.
func ID3FrameKey(id string) string { return id3Keys[id] }

// Flags of the ID3v2 tag header.
const (
	id3Unsync   = 0x80
	id3Extended = 0x40
	id3Footer   = 0x10
)

type id3Tag struct {
	version, flags byte
	size           int    // of the tag in the file, without its header
	extended       []byte // the extended header
	frames         []id3Frame
	rest           []byte // padding, a footer, or what cannot be read
}

// id3Frame is one frame, header and all.
type id3Frame struct {
	id  string
	raw []byte
}

// name is the frame's name in ID3v2.4, "" for one it has no place for.
func (f id3Frame) name(version byte) string {
	switch {
	case version == 2 || len(f.id) == 3:
		return id3From22[f.id] // iTunes puts these in ID3v2.3 tags too
	case version == 3 && (f.id == "TDAT" || f.id == "TIME" || f.id == "TSIZ"):
		return ""
	case version == 3 && f.id == "TYER":
		return "TDRC"
	case version == 3 && f.id == "TORY":
		return "TDOR"
	case f.id == "IPLS":
		return "TIPL"
	}
	return f.id
}

// holdsData is false for a frame that is empty, a text, comment, lyrics or link
// of nothing, or a track, disc or year of only zeros ("0/0"): a write may leave
// it out. It is true when in doubt.
func (f id3Frame) holdsData(version byte) bool {
	header := id3FrameHeader(version)
	body := f.raw[header:]
	if len(body) == 0 {
		return false
	}
	at := 0 // where its description starts
	switch f.name(version) {
	case "COMM", "USLT":
		at = 4 // after the encoding and language
	case "TXXX", "WXXX":
		at = 1
	case "TRCK", "TPOS", "TDRC":
		return slices.ContainsFunc(body[1:], func(c byte) bool { return holdsID3Text([]byte{c}) && c != '0' && c != '/' && c != '-' })
	default:
		return f.id[0] != 'T' || holdsID3Text(body[1:])
	}
	if header == 10 && f.raw[9] != 0 || len(body) < at {
		return true // compressed, encrypted or cut off
	}
	return holdsID3Text(id3Described(body[0], body[at:]))
}

// id3Described returns what follows the description that b starts with, or all
// of b when the description has no end: TagLib reads neither part then.
func id3Described(encoding byte, b []byte) []byte {
	if encoding != 1 && encoding != 2 {
		if _, text, ok := bytes.Cut(b, []byte{0}); ok {
			return text
		}
		return b
	}
	for i := 0; i+1 < len(b); i += 2 { // UTF-16
		if b[i] == 0 && b[i+1] == 0 {
			return b[i+2:]
		}
	}
	return b
}

// holdsID3Text is whether b is more than spaces, zeros and byte order marks.
func holdsID3Text(b []byte) bool {
	return slices.ContainsFunc(b, func(c byte) bool { return c != 0 && c != 0xFF && c != 0xFE && c != ' ' })
}

func id3FrameHeader(version byte) int {
	if version == 2 {
		return 6
	}
	return 10
}

// editID3 lets edit change the ID3v2 tag of the file at path and writes it back
// into the same bytes. What the tag then needs less is padding.
func editID3(path string, edit func(*id3Tag)) (err error) {
	fh, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("open for its ID3 frames: %w", err)
	}
	defer func() { err = errors.Join(err, fh.Close()) }()
	t, at, err := readID3(fh)
	if err != nil || t == nil {
		return err
	}
	before := t.bytes()
	edit(t)
	after := t.bytes()
	if string(before) == string(after) {
		return nil
	}
	if n := t.size - len(after); n > 0 {
		after = append(after, make([]byte, n)...)
	}
	if _, err := fh.WriteAt(after, at+10); err != nil {
		return fmt.Errorf("write its ID3 frames: %w", err)
	}
	if _, err := fh.WriteAt([]byte{t.flags}, at+5); err != nil {
		return fmt.Errorf("write its ID3 header: %w", err)
	}
	return nil
}

func (t *id3Tag) bytes() []byte {
	b := slices.Clone(t.extended)
	for _, f := range t.frames {
		b = append(b, f.raw...)
	}
	return append(b, t.rest...)
}

// readID3 reads the ID3v2 tag of r, walking its frames as TagLib does, and
// returns it with where it starts. It returns nil when r has none.
func readID3(r *os.File) (*id3Tag, int64, error) {
	st, err := r.Stat()
	if err != nil {
		return nil, 0, fmt.Errorf("stat for its ID3 frames: %w", err)
	}
	at, ok, err := id3v2Start(r, st.Size())
	if err != nil || !ok {
		return nil, 0, err
	}
	var head [10]byte
	if _, err := r.ReadAt(head[:], at); err != nil {
		return nil, 0, fmt.Errorf("read its ID3 header: %w", err)
	}
	size, ok := syncSafe(head[6:])
	if version := head[3]; !ok || version < 2 || version > 4 {
		return nil, 0, nil // TagLib reads no tag here either
	}
	data := make([]byte, min(int64(size), st.Size()-at-10))
	if _, err := r.ReadAt(data, at+10); err != nil {
		return nil, 0, fmt.Errorf("read its ID3 tag: %w", err)
	}
	t := &id3Tag{version: head[3], flags: head[5], size: len(data)}
	if t.version <= 3 && t.flags&id3Unsync != 0 {
		// The whole tag has a 00 put in after each FF. Without them it is shorter,
		// so it can be written back as a plain one.
		data = withoutEscapes(data)
		t.flags &^= id3Unsync
	}
	t.split(data)
	return t, at, nil
}

func withoutEscapes(data []byte) []byte {
	out := make([]byte, 0, len(data))
	for i, b := range data {
		if b != 0 || i == 0 || data[i-1] != 0xFF {
			out = append(out, b)
		}
	}
	return out
}

// split cuts data, a tag after its header, into t's parts.
func (t *id3Tag) split(data []byte) {
	if t.version > 2 && t.flags&id3Extended != 0 && len(data) >= 4 {
		n, ok := syncSafe(data)
		if t.version == 3 { // its size leaves out the size field itself
			n = 4 + int(binary.BigEndian.Uint32(data))
		}
		if ok && n <= len(data) {
			t.extended, data = data[:n], data[n:]
		}
	}
	header := id3FrameHeader(t.version)
	for len(data) >= header {
		id, ok := t.frameID(data)
		if !ok {
			break
		}
		size := t.frameSize(data)
		if size > len(data)-header {
			break
		}
		t.frames = append(t.frames, id3Frame{id: id, raw: data[: header+size : header+size]})
		data = data[header+size:]
	}
	t.rest = data
}

// frameID reads the frame name data starts with; false when it is none.
func (t *id3Tag) frameID(data []byte) (string, bool) {
	n := 4
	if t.version == 2 || t.version == 3 && len(data) > 3 && data[3] == 0 { // iTunes
		n = 3
	}
	if len(data) < n {
		return "", false
	}
	for _, c := range data[:n] {
		if (c < 'A' || c > 'Z') && (c < '0' || c > '9') {
			return "", false
		}
	}
	return string(data[:n]), true
}

func (t *id3Tag) frameSize(data []byte) int {
	if t.version == 2 {
		return int(data[3])<<16 | int(data[4])<<8 | int(data[5])
	}
	plain := int(binary.BigEndian.Uint32(data[4:]))
	if t.version == 3 {
		return plain
	}
	// iTunes writes these sizes the ID3v2.3 way; the frame that has to follow
	// tells which it is.
	follows := func(n int) bool {
		if n > len(data)-10 {
			return false
		}
		_, ok := t.frameID(data[10+n:])
		return ok
	}
	n, ok := syncSafe(data[4:])
	if !ok || n > 127 && !follows(n) && follows(plain) {
		return plain
	}
	return n
}

// syncSafe reads the 4-byte size at b, 7 bits to a byte; false when it is none.
func syncSafe(b []byte) (int, bool) {
	n := 0
	for _, c := range b[:4] {
		if c >= 0x80 {
			return 0, false
		}
		n = n<<7 | int(c)
	}
	return n, true
}

// id3From22 is TagLib's table of the ID3v2.4 names of ID3v2.2 frames.
var id3From22 = map[string]string{
	"BUF": "RBUF", "CNT": "PCNT", "COM": "COMM", "CRA": "AENC", "ETC": "ETCO", "GEO": "GEOB",
	"IPL": "TIPL", "MCI": "MCDI", "MLL": "MLLT", "POP": "POPM", "REV": "RVRB", "SLT": "SYLT",
	"STC": "SYTC", "TAL": "TALB", "TBP": "TBPM", "TCM": "TCOM", "TCO": "TCON", "TCP": "TCMP",
	"TCR": "TCOP", "TDY": "TDLY", "TEN": "TENC", "TFT": "TFLT", "TKE": "TKEY", "TLA": "TLAN",
	"TLE": "TLEN", "TMT": "TMED", "TOA": "TOAL", "TOF": "TOFN", "TOL": "TOLY", "TOR": "TDOR",
	"TOT": "TOAL", "TP1": "TPE1", "TP2": "TPE2", "TP3": "TPE3", "TP4": "TPE4", "TPA": "TPOS",
	"TPB": "TPUB", "TRC": "TSRC", "TRD": "TDRC", "TRK": "TRCK", "TS2": "TSO2", "TSA": "TSOA",
	"TSC": "TSOC", "TSP": "TSOP", "TSS": "TSSE", "TST": "TSOT", "TT1": "TIT1", "TT2": "TIT2",
	"TT3": "TIT3", "TXT": "TOLY", "TXX": "TXXX", "TYE": "TDRC", "UFI": "UFID", "ULT": "USLT",
	"WAF": "WOAF", "WAR": "WOAR", "WAS": "WOAS", "WCM": "WCOM", "WCP": "WCOP", "WPB": "WPUB",
	"WXX": "WXXX", "PCS": "PCST", "TCT": "TCAT", "TDR": "TDRL", "TDS": "TDES", "TID": "TGID",
	"WFD": "WFED", "MVN": "MVNM", "MVI": "MVIN", "GP1": "GRP1",
}

// id3Keys is TagLib's table of the property each frame shows as.
var id3Keys = map[string]string{
	"TALB": "ALBUM", "TBPM": "BPM", "TCOM": "COMPOSER", "TCON": "GENRE", "TCOP": "COPYRIGHT",
	"TDEN": "ENCODINGTIME", "TDLY": "PLAYLISTDELAY", "TDOR": "ORIGINALDATE", "TDRC": "DATE",
	"TDRL": "RELEASEDATE", "TDTG": "TAGGINGDATE", "TENC": "ENCODEDBY", "TEXT": "LYRICIST",
	"TFLT": "FILETYPE", "TIT1": "WORK", "TIT2": "TITLE", "TIT3": "SUBTITLE", "TKEY": "INITIALKEY",
	"TLAN": "LANGUAGE", "TLEN": "LENGTH", "TMED": "MEDIA", "TMOO": "MOOD", "TOAL": "ORIGINALALBUM",
	"TOFN": "ORIGINALFILENAME", "TOLY": "ORIGINALLYRICIST", "TOPE": "ORIGINALARTIST", "TOWN": "OWNER",
	"TPE1": "ARTIST", "TPE2": "ALBUMARTIST", "TPE3": "CONDUCTOR", "TPE4": "REMIXER",
	"TPOS": "DISCNUMBER", "TPRO": "PRODUCEDNOTICE", "TPUB": "LABEL", "TRCK": "TRACKNUMBER",
	"TRSN": "RADIOSTATION", "TRSO": "RADIOSTATIONOWNER", "TSOA": "ALBUMSORT", "TSOC": "COMPOSERSORT",
	"TSOP": "ARTISTSORT", "TSOT": "TITLESORT", "TSO2": "ALBUMARTISTSORT", "TSRC": "ISRC",
	"TSSE": "ENCODING", "TSST": "DISCSUBTITLE", "WCOP": "COPYRIGHTURL", "WOAF": "FILEWEBPAGE",
	"WOAR": "ARTISTWEBPAGE", "WOAS": "AUDIOSOURCEWEBPAGE", "WORS": "RADIOSTATIONWEBPAGE",
	"WPAY": "PAYMENTWEBPAGE", "WPUB": "PUBLISHERWEBPAGE", "COMM": "COMMENT", "PCST": "PODCAST",
	"TCAT": "PODCASTCATEGORY", "TDES": "PODCASTDESC", "TGID": "PODCASTID", "WFED": "PODCASTURL",
	"MVNM": "MOVEMENTNAME", "MVIN": "MOVEMENTNUMBER", "GRP1": "GROUPING", "TCMP": "COMPILATION",
}

// id3v2Start returns where the ID3v2 tag of the size-byte file r starts: at its
// first byte, or in the "ID3 " chunk of a WAV or AIFF file.
func id3v2Start(r *os.File, size int64) (int64, bool, error) {
	var b [12]byte
	read := func(n int, at int64) (bool, error) {
		if at+int64(n) > size {
			return false, nil
		}
		if _, err := r.ReadAt(b[:n], at); err != nil {
			return false, fmt.Errorf("look for its ID3 tag: %w", err)
		}
		return true, nil
	}
	if ok, err := read(12, 0); !ok || err != nil {
		return 0, false, err
	}
	if string(b[:3]) == "ID3" {
		return 0, true, nil
	}
	little := false // the byte order of its sizes
	switch form := string(b[8:12]); {
	case string(b[:4]) == "RIFF" && form == "WAVE":
		little = true
	case string(b[:4]) == "FORM" && (form == "AIFF" || form == "AIFC"):
	default:
		return 0, false, nil
	}
	for at := int64(12); ; {
		ok, err := read(8, at)
		if !ok || err != nil {
			return 0, false, err
		}
		name, n := string(b[:4]), int64(binary.BigEndian.Uint32(b[4:8]))
		if little {
			n = int64(binary.LittleEndian.Uint32(b[4:8]))
		}
		if name == "ID3 " || name == "id3 " {
			ok, err := read(10, at+8)
			return at + 8, ok && string(b[:3]) == "ID3", err
		}
		at += 8 + n + n&1 // chunks start on an even byte
	}
}
