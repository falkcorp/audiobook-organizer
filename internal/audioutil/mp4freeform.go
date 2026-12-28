// file: internal/audioutil/mp4freeform.go
// guid: 92e5dccf-daf4-4ecd-bc58-fdc7bb1df523

package audioutil

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
)

// itunesMean is the namespace TagLib reads and writes custom MP4 tags in.
const itunesMean = "com.apple.iTunes"

// mp4MaxFreeformName bounds the mean and name boxes read into memory.
const mp4MaxFreeformName = 1 << 10

// UppercaseMP4TagNames renames, in place, the custom iTunes tags ("----"
// atoms) of the MP4 file at path whose name is one of keys in another case:
// "publisher" becomes "PUBLISHER". keys are upper case. Any other file, tag or
// namespace is left alone.
//
// TagLib names tags without case but stores them with it. Writing PUBLISHER to
// a file that has "publisher" adds a second atom and leaves the first, which
// then answers for both: the new value cannot be read back, and the next key
// written copies the old one over it. A tag under the old name cannot be
// removed either. With the name in capitals first, TagLib replaces it.
//
// Only letters change case, so no byte moves and no size changes. The caller
// passes a temporary copy of a library file, never the file itself.
func UppercaseMP4TagNames(path string, keys map[string]bool) (err error) {
	fh, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("open for its tag names: %w", err)
	}
	defer func() { err = errors.Join(err, fh.Close()) }()
	st, err := fh.Stat()
	if err != nil {
		return fmt.Errorf("stat for its tag names: %w", err)
	}
	var head [8]byte
	if _, err := fh.ReadAt(head[:], 0); err != nil {
		if errors.Is(err, io.EOF) {
			return nil // too short to be an MP4
		}
		return fmt.Errorf("read for its tag names: %w", err)
	}
	if string(head[4:]) != "ftyp" {
		return nil
	}
	meta, ok := mp4Child(fh, mp4Box{end: st.Size()}, "moov", "udta", "meta")
	if !ok {
		return nil
	}
	// The children follow a version field, which QuickTime files leave out.
	ilst, ok := mp4Child(fh, mp4Box{start: meta.start + 4, end: meta.end}, "ilst")
	if !ok {
		if ilst, ok = mp4Child(fh, meta, "ilst"); !ok {
			return nil
		}
	}
	mp4Boxes(fh, ilst.start, ilst.end, func(item mp4Box) bool {
		if item.kind != "----" {
			return true
		}
		mean, _, meanOK := mp4FreeformText(fh, item, "mean")
		name, at, nameOK := mp4FreeformText(fh, item, "name")
		if !meanOK || !nameOK || string(mean) != itunesMean {
			return true
		}
		upper := asciiUpper(name)
		if bytes.Equal(upper, name) || !keys[string(upper)] {
			return true
		}
		if _, werr := fh.WriteAt(upper, at); werr != nil {
			err = fmt.Errorf("rename tag %q: %w", name, werr)
		}
		return err == nil
	})
	return err
}

// mp4FreeformText returns the text of item's kind box and where it starts.
func mp4FreeformText(r *os.File, item mp4Box, kind string) ([]byte, int64, bool) {
	b, ok := mp4Child(r, item, kind)
	at := b.start + 4 // after version and flags
	if !ok || at > b.end || b.end-at > mp4MaxFreeformName {
		return nil, 0, false
	}
	text := make([]byte, b.end-at)
	if _, err := r.ReadAt(text, at); err != nil {
		return nil, 0, false
	}
	return text, at, true
}

// asciiUpper is b with a to z in capitals; it never changes the length.
func asciiUpper(b []byte) []byte {
	out := bytes.Clone(b)
	for i, c := range out {
		if c >= 'a' && c <= 'z' {
			out[i] = c - ('a' - 'A')
		}
	}
	return out
}
