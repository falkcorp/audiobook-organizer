// file: internal/audiobooks/hidden_names.go
// guid: 56a640b2-de8f-4e17-ad6d-24bc15754bff

package audiobooks

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sync/errgroup"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// HiddenNames answers whether free text names a book one audience may not
// see: by its id, title, path, or one of its files' paths or names. It is for
// the records that describe books in prose or in a payload of no fixed shape
// (activity rows, operation results and changes), where HiddenFrom's id set
// alone would leave a title or a file name standing.
//
// Nil names nothing (the owner's), and every method works on nil.
//
// It matches what the store holds NOW. Text naming a hidden book by a title
// or path it no longer has is not recognized.
type HiddenNames struct {
	ids HiddenSet
	key string
	// byToken holds the names by their first run of letters and digits, so
	// a text is scanned once however many books are hidden.
	byToken map[string]*nameBucket
}

type nameBucket struct {
	lens  []int
	names map[string]struct{}
}

type namesStoreReader interface {
	GetBookFiles(bookID string) ([]database.BookFile, error)
}

type namesEntry struct {
	at    time.Time
	gen   uint64
	names *HiddenNames
}

var namesCache sync.Map // excludedKey -> namesEntry

// HiddenNamesFrom is HiddenFrom with the names of those books: read at most
// once per excludedTTL, an error (fail closed) from a store that cannot say.
func HiddenNamesFrom(ctx context.Context, store any) (*HiddenNames, error) {
	return cachedFor(ctx, store, &namesCache, func(e namesEntry) (time.Time, uint64) { return e.at, e.gen },
		func(key excludedKey, gen uint64) (namesEntry, error) {
			at := time.Now()
			sums, err := hiddenSummaries(store, key.aud)
			if err != nil {
				return namesEntry{}, err
			}
			n, err := buildHiddenNames(ctx, store, sums)
			if err != nil {
				return namesEntry{}, err
			}
			n.key = fmt.Sprintf("%s@%d", key.aud, gen)
			return namesEntry{at: at, gen: gen, names: n}, nil
		}, func(e namesEntry) *HiddenNames { return e.names })
}

func buildHiddenNames(ctx context.Context, store any, sums []database.BookSummary) (*HiddenNames, error) {
	r, ok := database.AsCapability[namesStoreReader](store)
	if !ok {
		return nil, fmt.Errorf("store cannot list the files of the books an audience may not see")
	}
	files := make([][]database.BookFile, len(sums))
	g, _ := errgroup.WithContext(ctx)
	g.SetLimit(runtime.NumCPU())
	for i := range sums {
		g.Go(func() (err error) {
			files[i], err = r.GetBookFiles(sums[i].ID)
			return err
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	n := &HiddenNames{ids: make(HiddenSet, len(sums)), byToken: map[string]*nameBucket{}}
	for i := range sums {
		b := &sums[i]
		n.ids[b.ID] = struct{}{}
		n.add(b.ID)
		n.addNamed(b.Title)
		n.addPath(b.FilePath)
		if b.OriginalFilename != nil {
			n.addPath(*b.OriginalFilename)
		}
		for _, f := range files[i] {
			n.addPath(f.FilePath)
			n.addPath(f.ITunesPath)
			n.addPath(f.OriginalFilename)
		}
	}
	return n, nil
}

// addPath adds a file or folder path and its last element.
func (n *HiddenNames) addPath(p string) {
	if strings.ContainsRune(p, filepath.Separator) {
		n.add(p)
		p = filepath.Base(p)
	}
	n.addNamed(p)
}

// partWords name a piece of any book: "Track 01.mp3" says nothing about whose
// track it is, and as a name it would match every other book's.
var partWords = map[string]bool{
	"track": true, "chapter": true, "part": true, "disc": true, "disk": true, "cd": true, "side": true, "file": true,
}

// addNamed adds a title or a file name, unless it names no particular book:
// fewer than two letters ("1984", "01.mp3") or only a part word.
func (n *HiddenNames) addNamed(s string) {
	stem := s
	if ext := filepath.Ext(s); len(ext) > 1 && len(ext) <= 5 && !strings.Contains(ext, " ") {
		stem = strings.TrimSuffix(s, ext)
	}
	letters, specific := 0, false
	for _, w := range strings.FieldsFunc(stem, func(r rune) bool { return !unicode.IsLetter(r) }) {
		letters += utf8.RuneCountInString(w)
		if !partWords[strings.ToLower(w)] {
			specific = true
		}
	}
	if letters >= 2 && specific {
		n.add(s)
	}
}

func isWordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

func (n *HiddenNames) add(name string) {
	name = strings.TrimFunc(name, func(r rune) bool { return !isWordRune(r) })
	if name == "" {
		return
	}
	token := name
	if end := strings.IndexFunc(name, func(r rune) bool { return !isWordRune(r) }); end > 0 {
		token = name[:end]
	}
	b := n.byToken[token]
	if b == nil {
		b = &nameBucket{names: map[string]struct{}{}}
		n.byToken[token] = b
	}
	if _, dup := b.names[name]; dup {
		return
	}
	b.names[name] = struct{}{}
	for _, l := range b.lens {
		if l == len(name) {
			return
		}
	}
	b.lens = append(b.lens, len(name))
}

// Has reports whether bookID is hidden.
func (n *HiddenNames) Has(bookID string) bool { return n != nil && n.ids.Has(bookID) }

// Key names whose view n is and since which change of it, for a cache of
// answers narrowed by n. The owner's is "".
func (n *HiddenNames) Key() string {
	if n == nil {
		return ""
	}
	return n.key
}

// Mentions reports whether any of texts names a hidden book, as whole words
// and in the book's own upper and lower case.
func (n *HiddenNames) Mentions(texts ...string) bool {
	if n == nil || len(n.byToken) == 0 {
		return false
	}
	for _, t := range texts {
		if n.mentions(t) {
			return true
		}
	}
	return false
}

func (n *HiddenNames) mentions(text string) bool {
	start := -1 // of the current word
	check := func(end int) bool {
		b := n.byToken[text[start:end]]
		if b == nil {
			return false
		}
		for _, l := range b.lens {
			stop := start + l
			if stop > len(text) {
				continue
			}
			if _, ok := b.names[text[start:stop]]; !ok {
				continue
			}
			if r, _ := utf8.DecodeRuneInString(text[stop:]); stop == len(text) || !isWordRune(r) {
				return true
			}
		}
		return false
	}
	for i, r := range text {
		switch {
		case isWordRune(r):
			if start < 0 {
				start = i
			}
		case start >= 0:
			if check(i) {
				return true
			}
			start = -1
		}
	}
	return start >= 0 && check(len(text))
}

// RedactJSON is raw without what names a hidden book. In a list the entry is
// dropped; in an object an entry keyed by the book is dropped, and an object
// that itself says the name (a book's row, a message) goes whole. What is left
// of a document that goes whole is null. raw comes back unchanged, byte for
// byte, when nothing in it names one. Text that is not JSON is judged as text.
func (n *HiddenNames) RedactJSON(raw []byte) []byte {
	if n == nil || len(raw) == 0 {
		return raw
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	err := dec.Decode(&v)
	if err == nil {
		if _, more := dec.Token(); more != io.EOF {
			err = fmt.Errorf("more than one JSON value")
		}
	}
	if err != nil {
		if n.Mentions(string(raw)) {
			return []byte("null")
		}
		return raw
	}
	v, keep, changed := n.redact(v)
	if !keep {
		return []byte("null")
	}
	if !changed {
		return raw
	}
	out, err := json.Marshal(v)
	if err != nil {
		return []byte("null")
	}
	return out
}

// Redacted is v, a value about to be sent as JSON, without what names a hidden
// book (RedactJSON). The owner gets v itself.
func (n *HiddenNames) Redacted(v any) any {
	if n == nil {
		return v
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil // cannot be judged, so cannot be shown
	}
	return json.RawMessage(n.RedactJSON(raw))
}

// redact reports v without what names a hidden book, whether anything of it
// stays, and whether it changed.
func (n *HiddenNames) redact(v any) (out any, keep, changed bool) {
	switch v := v.(type) {
	case string:
		return v, !n.Mentions(v), false
	case []any:
		kept := make([]any, 0, len(v))
		for _, e := range v {
			e, keep, ch := n.redact(e)
			changed = changed || ch || !keep
			if keep {
				kept = append(kept, e)
			}
		}
		return kept, true, changed
	case map[string]any:
		for k, e := range v {
			if _, isText := e.(string); !isText && n.Mentions(k) {
				delete(v, k)
				changed = true
				continue
			}
			e, keep, ch := n.redact(e)
			if _, isText := e.(string); isText && (!keep || n.Mentions(k)) {
				return nil, false, true
			}
			if !keep {
				delete(v, k)
				changed = true
				continue
			}
			if ch {
				v[k], changed = e, true
			}
		}
		return v, true, changed
	default:
		return v, true, false
	}
}
