// file: internal/audioutil/mp4tags.go
// guid: 5f3c1c0e-8f0b-4d57-9a0e-3a5d4b7c21f6

package audioutil

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// mp4Properties names the property TagLib shows an MP4 atom as (its
// ItemFactory::namePropertyMap). A custom tag not listed is shown under its own
// name in capitals.
var mp4Properties = map[string]string{
	"\xa9nam": "TITLE", "\xa9ART": "ARTIST", "\xa9alb": "ALBUM", "\xa9cmt": "COMMENT", "\xa9gen": "GENRE", "gnre": "GENRE",
	"\xa9day": "DATE", "\xa9wrt": "COMPOSER", "\xa9grp": "GROUPING", "aART": "ALBUMARTIST", "trkn": "TRACKNUMBER",
	"disk": "DISCNUMBER", "cpil": "COMPILATION", "tmpo": "BPM", "cprt": "COPYRIGHT", "\xa9lyr": "LYRICS", "\xa9too": "ENCODING",
	"\xa9enc": "ENCODEDBY", "soal": "ALBUMSORT", "soaa": "ALBUMARTISTSORT", "soar": "ARTISTSORT", "sonm": "TITLESORT",
	"soco": "COMPOSERSORT", "sosn": "SHOWSORT", "shwm": "SHOWWORKMOVEMENT", "pgap": "GAPLESSPLAYBACK", "pcst": "PODCAST",
	"catg": "PODCASTCATEGORY", "desc": "PODCASTDESC", "egid": "PODCASTID", "purl": "PODCASTURL", "tves": "TVEPISODE",
	"tven": "TVEPISODEID", "tvnn": "TVNETWORK", "tvsn": "TVSEASON", "tvsh": "TVSHOW", "\xa9wrk": "WORK",
	"\xa9mvn": "MOVEMENTNAME", "\xa9mvi": "MOVEMENTNUMBER", "\xa9mvc": "MOVEMENTCOUNT", "ownr": "OWNER",

	"MUSICBRAINZ TRACK ID": "MUSICBRAINZ_TRACKID", "MUSICBRAINZ ARTIST ID": "MUSICBRAINZ_ARTISTID",
	"MUSICBRAINZ ALBUM ID": "MUSICBRAINZ_ALBUMID", "MUSICBRAINZ ALBUM ARTIST ID": "MUSICBRAINZ_ALBUMARTISTID",
	"MUSICBRAINZ RELEASE GROUP ID": "MUSICBRAINZ_RELEASEGROUPID", "MUSICBRAINZ RELEASE TRACK ID": "MUSICBRAINZ_RELEASETRACKID",
	"MUSICBRAINZ WORK ID": "MUSICBRAINZ_WORKID", "MUSICBRAINZ ALBUM RELEASE COUNTRY": "RELEASECOUNTRY",
	"MUSICBRAINZ ALBUM STATUS": "RELEASESTATUS", "MUSICBRAINZ ALBUM TYPE": "RELEASETYPE",
}

// mp4MaxTagValue bounds a value held in memory; a longer one is hashed.
const mp4MaxTagValue = 1 << 16

// MP4Tag is one value of a tag as the file stores it.
type MP4Tag struct {
	// Property is the name TagLib shows the tag under, or the atom's own name
	// for one TagLib does not show.
	Property string
	// Value is comparable with the same value written by TagLib, which may use
	// another width for a number. It is "" when only the presence of a value
	// can be compared: a cover, or a genre stored as its number.
	Value string
}

// MP4Tags lists the values the MP4 file at path stores in its iTunes tag list,
// those TagLib does not show too. A value of only zeros or blanks says nothing and is left
// out. A file that is not an MP4, or has no tag list, has none.
func MP4Tags(path string) (tags []MP4Tag, err error) {
	fh, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open for its tags: %w", err)
	}
	defer func() { err = errors.Join(err, fh.Close()) }()
	ilst, ok, err := mp4TagList(fh)
	if err != nil || !ok {
		return nil, err
	}
	mp4Boxes(fh, ilst.start, ilst.end, func(item mp4Box) bool {
		var found []MP4Tag
		found, err = mp4ItemTags(fh, item)
		tags = append(tags, found...)
		return err == nil
	})
	return tags, err
}

// mp4TagList finds the iTunes tag list of fh; ok is false when it has none.
func mp4TagList(fh *os.File) (ilst mp4Box, ok bool, err error) {
	st, err := fh.Stat()
	if err != nil {
		return ilst, false, fmt.Errorf("stat for its tags: %w", err)
	}
	var head [8]byte
	if _, err := fh.ReadAt(head[:], 0); err != nil {
		if errors.Is(err, io.EOF) {
			return ilst, false, nil // too short to be an MP4
		}
		return ilst, false, fmt.Errorf("read for its tags: %w", err)
	}
	if string(head[4:]) != "ftyp" {
		return ilst, false, nil
	}
	meta, ok := mp4Child(fh, mp4Box{end: st.Size()}, "moov", "udta", "meta")
	if !ok {
		return ilst, false, nil
	}
	// The children follow a version field, which QuickTime files leave out.
	if ilst, ok = mp4Child(fh, mp4Box{start: meta.start + 4, end: meta.end}, "ilst"); !ok {
		ilst, ok = mp4Child(fh, meta, "ilst")
	}
	return ilst, ok, nil
}

func mp4ItemTags(fh *os.File, item mp4Box) ([]MP4Tag, error) {
	if item.kind == "free" {
		return nil, nil
	}
	name := item.kind
	if name == "----" {
		mean, _, _ := mp4FreeformText(fh, item, "mean")
		own, _, _ := mp4FreeformText(fh, item, "name")
		name = string(own)
		if string(mean) == itunesMean {
			name = strings.ToUpper(name)
		} else {
			name = string(mean) + ":" + name
		}
	}
	property := name
	if p, ok := mp4Properties[name]; ok {
		property = p
	}
	var tags []MP4Tag
	var err error
	add := func(b mp4Box) {
		var value string
		if value, err = mp4TagValue(fh, item.kind, b); err != nil || value == "" {
			return
		}
		if item.kind == "covr" || item.kind == "gnre" {
			value = ""
		}
		tags = append(tags, MP4Tag{property, value})
	}
	data := false
	mp4Boxes(fh, item.start, item.end, func(b mp4Box) bool {
		if b.kind == "data" {
			data = true
			b.start = min(b.start+8, b.end) // after its type and locale
			add(b)
		}
		return err == nil
	})
	if !data {
		add(item)
	}
	return tags, err
}

// mp4TagValue is the comparable form of the value in b, "" for nothing.
func mp4TagValue(fh *os.File, kind string, b mp4Box) (string, error) {
	size := b.end - b.start
	if size > mp4MaxTagValue {
		h := sha256.New()
		if _, err := io.Copy(h, io.NewSectionReader(fh, b.start, size)); err != nil {
			return "", fmt.Errorf("read tag %q: %w", kind, err)
		}
		return string(h.Sum(nil)), nil
	}
	raw := make([]byte, size)
	if _, err := fh.ReadAt(raw, b.start); err != nil {
		return "", fmt.Errorf("read tag %q: %w", kind, err)
	}
	if (kind == "trkn" || kind == "disk") && size >= 4 {
		var of uint16 // the total, which may be left out, as may what follows it
		if size >= 6 {
			of = binary.BigEndian.Uint16(raw[4:])
		}
		n := binary.BigEndian.Uint16(raw[2:])
		if n == 0 && of == 0 {
			return "", nil
		}
		return fmt.Sprintf("%d/%d", n, of), nil
	}
	// A number may be stored in more bytes than it needs, a text end in zeros.
	raw = bytes.Trim(raw, "\x00")
	if len(bytes.TrimSpace(raw)) == 0 {
		return "", nil
	}
	return string(raw), nil
}
