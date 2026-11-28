// file: scripts/r2corpus/shapedr2/template.go
// version: 0.1.0
// guid: 3b8e5c17-92d4-4f0a-8a6b-1c7d2e9f40a5
// last-edited: 2026-11-22

//go:build r2corpus_shaped_r2

package main

import (
	"bytes"
	"encoding/json"
	"io"
	"regexp"
	"sort"
	"strconv"
	"time"
)

// slotKind says how a slot's replacement is computed for one clone.
type slotKind uint8

const (
	kRole slotKind = iota // an id the clone owns: params.ids[role]
	kT20                  // a 20-digit zero-padded UnixNano, shifted with the unit's clock
	kRFC                  // an RFC 3339 timestamp string, shifted with the unit's clock
	kNum                  // a decimal number the clone owns: params.num
)

// slot is one literal of a template row that a clone rewrites: every occurrence
// of lit in the row is replaced.
type slot struct {
	lit  string
	kind slotKind
	role int   // kRole
	ns   int64 // kT20, kRFC: the literal as UnixNano
}

// tmpl is a fixture row prepared for cloning: the bytes cut at every slot
// occurrence, so a clone writes its own value where the template held its
// own, and one insertion point where a JSON value grows to the size the family
// needs (padding is applied to the longest string value of a JSON document only;
// never a key, a number, or a slot literal).
type tmpl struct {
	segs    [][]byte
	idx     []int // slot index between segs[i] and segs[i+1]
	baseLen int
	sized   bool
	padSeg  int
	padOff  int
	// removable bytes right before the insertion point may be dropped to shrink.
	removable int
}

type occurrence struct{ pos, n, slot int }

// compile cuts raw at the occurrences of the slots' literals. pad names the one
// top-level string field of a JSON value that may grow or shrink (padFields); ""
// leaves the value at its own size, and so does a value that has no such field.
// Nothing else is ever resized: a hash, an ID, a timestamp, an enum or a blob is
// typed, and a clone that padded one would decode as a different value or not at
// all (the R0 generator padded an API key's token hash until it was no SHA-256).
func compile(raw []byte, slots []slot, pad string) tmpl {
	var occ []occurrence
	for si, s := range slots {
		if s.lit == "" {
			continue
		}
		lit := []byte(s.lit)
		for from := 0; ; {
			i := bytes.Index(raw[from:], lit)
			if i < 0 {
				break
			}
			occ = append(occ, occurrence{from + i, len(lit), si})
			from += i + len(lit)
		}
	}
	sort.Slice(occ, func(a, b int) bool {
		if occ[a].pos != occ[b].pos {
			return occ[a].pos < occ[b].pos
		}
		return occ[a].n > occ[b].n
	})
	kept := occ[:0]
	end := 0
	for _, o := range occ {
		if o.pos < end {
			continue // overlaps a longer or earlier literal
		}
		kept = append(kept, o)
		end = o.pos + o.n
	}
	t := tmpl{}
	prev := 0
	for _, o := range kept {
		t.segs = append(t.segs, raw[prev:o.pos])
		t.idx = append(t.idx, o.slot)
		prev = o.pos + o.n
	}
	t.segs = append(t.segs, raw[prev:])
	for _, s := range t.segs {
		t.baseLen += len(s)
	}
	if pad == "" || !json.Valid(raw) {
		return t
	}
	_, padAt, ok := stringField(raw, pad)
	if !ok {
		return t
	}
	// Map the field's closing quote (an offset into raw) to a segment. A closing
	// quote inside a slot's literal is the clone's own value: never padded.
	off := 0
	for i, sg := range t.segs {
		if padAt >= off && padAt <= off+len(sg) {
			t.padSeg, t.padOff = i, padAt-off
			// Only bytes of this segment may be dropped: the bytes before the
			// segment start are a slot's value (the clone's own), never cut.
			t.sized, t.removable = true, min(removableTail(raw[:padAt]), t.padOff)
			break
		}
		if i < len(kept) {
			off += len(sg) + kept[i].n
		}
	}
	return t
}

// size is the length of a clone with no resizing.
func (t *tmpl) size(vals []string) int {
	n := t.baseLen
	for _, si := range t.idx {
		n += len(vals[si])
	}
	return n
}

// build appends a clone to dst[:0]: the slots filled from vals, the value grown
// or shrunk to want when the template can be resized (want < 0: left as is).
func (t *tmpl) build(dst []byte, vals []string, want int) []byte {
	dst = dst[:0]
	pad, cut := 0, 0
	if t.sized && want >= 0 {
		if d := want - t.size(vals); d > 0 {
			pad = d
		} else if d < 0 {
			cut = min(-d, t.removable)
		}
	}
	for i, s := range t.segs {
		if i > 0 {
			dst = append(dst, vals[t.idx[i-1]]...)
		}
		if t.sized && i == t.padSeg {
			dst = append(dst, s[:t.padOff-cut]...)
			dst = appendPad(dst, pad, uint64(len(dst))+uint64(pad))
			dst = append(dst, s[t.padOff:]...)
			continue
		}
		dst = append(dst, s...)
	}
	return dst
}

// padWords is the vocabulary of the padding text: words, so a block compressor
// shrinks it a few times as it does production values (a run of one byte would
// compress away, random bytes not at all). Plain ASCII with no quote or
// backslash, valid inside any JSON string.
var padWords = [...]string{
	"batarang", "gotham", "arkham", "wayne", "manor", "cowl", "cape", "joker", "riddler", "penguin",
	"catwoman", "robin", "nightwing", "batgirl", "alfred", "gordon", "bane", "scarecrow", "crane", "dent",
	"harley", "quinn", "ivy", "freeze", "croc", "ra", "ghul", "talia", "lucius", "fox",
	"batmobile", "batcave", "belt", "grapnel", "signal", "tower", "asylum", "narrows", "robinson", "park",
}

// appendPad appends exactly n bytes of padding words chosen by a xorshift
// stream seeded from seed.
func appendPad(dst []byte, n int, seed uint64) []byte {
	x := 0x9e3779b97f4a7c15 ^ (seed * 0x100000001b3)
	if x == 0 {
		x = 1
	}
	for n > 0 {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		w := padWords[x%uint64(len(padWords))]
		if n <= len(w) {
			return append(dst, w[:n]...)
		}
		dst = append(dst, w...)
		dst = append(dst, ' ')
		n -= len(w) + 1
	}
	return dst
}

// stringField finds the top-level field name of a JSON object whose value is a
// string and returns the offsets of the string's content: start just after its
// opening quote, end at its closing quote. A later duplicate of the name wins,
// as it does for encoding/json.
func stringField(doc []byte, name string) (start, end int, ok bool) {
	dec := json.NewDecoder(bytes.NewReader(doc))
	depth := 0
	expectKey := false
	key := ""
	for {
		before := int(dec.InputOffset())
		tok, err := dec.Token()
		if err == io.EOF {
			return start, end, ok
		}
		if err != nil {
			return 0, 0, false
		}
		switch v := tok.(type) {
		case json.Delim:
			switch v {
			case '{':
				depth++
				expectKey = depth == 1
			case '[':
				depth++
			default:
				depth--
				if depth == 1 {
					expectKey = true
				}
			}
		case string:
			if depth == 1 && expectKey {
				key, expectKey = v, false
				continue
			}
			if depth == 1 && key == name {
				// Token's offsets: the string ends where the decoder now is;
				// the opening quote is the last '"' before the content.
				after := int(dec.InputOffset())
				q := bytes.IndexByte(doc[before:after], '"')
				if q >= 0 && doc[after-1] == '"' {
					start, end, ok = before+q+1, after-1, true
				}
			}
			if depth == 1 {
				expectKey = true
			}
		default:
			if depth == 1 {
				if key == name {
					ok = false // a later duplicate of the name that is not a string
				}
				expectKey = true
			}
		}
	}
}

// removableTail is how many bytes at the end of a string's content may be
// dropped and leave valid JSON: plain printable ASCII with no backslash, and,
// when a backslash precedes the run, not its first five bytes (they may be the
// tail of an escape such as a unicode escape).
func removableTail(before []byte) int {
	n := 0
	for i := len(before) - 1; i >= 0; i-- {
		c := before[i]
		if c == '\\' {
			return max(0, n-5)
		}
		if c == '"' {
			return n
		}
		if c < 0x20 || c > 0x7e {
			return max(0, n-5)
		}
		n++
	}
	return n
}

var rfcRE = regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d{1,9})?Z`)

// minNS is the first nanosecond a clock token may name: a 0001-01-01 zero time
// or a small counter is not a timestamp and is never shifted.
var minNS = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano()

// clockTokens returns the distinct 20-digit zero-padded UnixNano tokens and the
// RFC 3339 timestamps in raw, as slots of the right kind.
func clockTokens(raw []byte) (t20 []slot, rfc []slot) {
	seen := map[string]bool{}
	for i := 0; i+20 <= len(raw); {
		if raw[i] == '0' && isDigits(raw[i:i+20]) && (i == 0 || !isDigit(raw[i-1])) && (i+20 == len(raw) || !isDigit(raw[i+20])) {
			lit := string(raw[i : i+20])
			if ns, err := strconv.ParseInt(lit, 10, 64); err == nil && ns >= minNS && !seen[lit] {
				seen[lit] = true
				t20 = append(t20, slot{lit: lit, kind: kT20, ns: ns})
			}
			i += 20
			continue
		}
		i++
	}
	for _, m := range rfcRE.FindAll(raw, -1) {
		lit := string(m)
		if seen[lit] {
			continue
		}
		t, err := time.Parse(time.RFC3339Nano, lit)
		if err != nil || t.UnixNano() < minNS {
			continue
		}
		seen[lit] = true
		rfc = append(rfc, slot{lit: lit, kind: kRFC, ns: t.UnixNano()})
	}
	return t20, rfc
}

func isDigit(b byte) bool { return b >= '0' && b <= '9' }

func isDigits(b []byte) bool {
	for _, c := range b {
		if !isDigit(c) {
			return false
		}
	}
	return true
}
