// file: internal/books/store/file_tags.go
// guid: 6237901b-6451-4da3-8d7d-e279ede6a9ef

package store

import (
	"encoding/binary"
	"encoding/json"
	"iter"
	"maps"
	"slices"
	"strings"
)

// FileTags is an immutable tag name -> value set packed into one string.
//
// BookFile.RawTags is held in memory for every book_file row in the library. As
// a map[string]string it cost about 300 bytes of table per row whatever its size,
// plus one allocation per name and value; packed, it is one allocation with no
// pointers inside for the garbage collector to follow.
//
// Its JSON form is the same object a map[string]string has (names sorted), so
// stored rows and API responses did not change when the field's type did. The
// zero value is the empty set and is left out by omitempty.
//
// Layout: for each entry in name order, uvarint length + bytes for the name,
// then the same for the value. Lengths rather than separators, because an ID3
// value can hold NUL bytes. Build one with NewFileTags only.
type FileTags string

// NewFileTags packs m. A nil or empty map gives the zero value. Names are
// stored in one spelling (tagNames), so rows stored before a reader fix match
// the same lookups as new ones; a read repairs them in memory and the row's
// next write stores the repair.
func NewFileTags(m map[string]string) FileTags {
	if len(m) == 0 {
		return ""
	}
	m = tagNames(m)
	size := 0
	for k, v := range m {
		size += len(k) + len(v) + 2*binary.MaxVarintLen32
	}
	buf := make([]byte, 0, size)
	for _, k := range slices.Sorted(maps.Keys(m)) {
		buf = binary.AppendUvarint(buf, uint64(len(k)))
		buf = append(buf, k...)
		buf = binary.AppendUvarint(buf, uint64(len(m[k])))
		buf = append(buf, m[k]...)
	}
	return FileTags(buf)
}

// tagName is name with a damaged leading copyright sign repaired. An MP4 atom
// such as ©ART starts with the single byte 0xA9, which is not UTF-8: read as a
// string and stored as JSON, it became U+FFFD.
func tagName(name string) string {
	if rest, ok := strings.CutPrefix(name, "\xa9"); ok {
		return "©" + rest
	}
	if rest, ok := strings.CutPrefix(name, "\uFFFD"); ok {
		return "©" + rest
	}
	return name
}

// tagNames is m with every name through tagName; m itself when none changes. A
// name already spelled right keeps its value over a damaged twin.
func tagNames(m map[string]string) map[string]string {
	damaged := false
	for k := range m {
		if tagName(k) != k {
			damaged = true
			break
		}
	}
	if !damaged {
		return m
	}
	out := make(map[string]string, len(m))
	for _, k := range slices.Sorted(maps.Keys(m)) {
		name := tagName(k)
		if _, taken := m[name]; taken && name != k {
			continue
		}
		out[name] = m[k]
	}
	return out
}

// All yields every tag in name order.
func (t FileTags) All() iter.Seq2[string, string] {
	return func(yield func(string, string) bool) {
		rest := string(t)
		for rest != "" {
			var k, v string
			var ok bool
			if k, rest, ok = cutPacked(rest); !ok {
				return
			}
			if v, rest, ok = cutPacked(rest); !ok {
				return
			}
			if !yield(k, v) {
				return
			}
		}
	}
}

// cutPacked splits one length-prefixed string off the front of s.
func cutPacked(s string) (head, rest string, ok bool) {
	n, shift := uint64(0), 0
	for i := 0; i < len(s) && i < binary.MaxVarintLen64; i++ {
		n |= uint64(s[i]&0x7f) << shift
		if s[i] < 0x80 {
			s = s[i+1:]
			if n > uint64(len(s)) {
				return "", "", false
			}
			return s[:n], s[n:], true
		}
		shift += 7
	}
	return "", "", false
}

// Get returns the value stored under exactly this name.
func (t FileTags) Get(name string) (string, bool) {
	for k, v := range t.All() {
		if k == name {
			return v, true
		}
	}
	return "", false
}

// Len is the number of tags.
func (t FileTags) Len() int {
	n := 0
	for range t.All() {
		n++
	}
	return n
}

// Map returns the tags as a new map the caller owns, nil when there are none.
func (t FileTags) Map() map[string]string {
	if t == "" {
		return nil
	}
	m := make(map[string]string)
	for k, v := range t.All() {
		// Cloned so that keeping one value does not keep the whole set alive.
		m[strings.Clone(k)] = strings.Clone(v)
	}
	return m
}

// MarshalJSON writes the object map[string]string would.
func (t FileTags) MarshalJSON() ([]byte, error) {
	if t == "" {
		return []byte("{}"), nil
	}
	return json.Marshal(t.Map())
}

// UnmarshalJSON reads a JSON object of strings, or null.
func (t *FileTags) UnmarshalJSON(b []byte) error {
	var m map[string]string
	if err := json.Unmarshal(b, &m); err != nil {
		return err
	}
	*t = NewFileTags(m)
	return nil
}
