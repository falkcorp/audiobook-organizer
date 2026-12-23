// file: internal/plugins/maintenance/hidden_copies_listed.go
// guid: 081f0a72-71a0-4d20-8eb7-ae4887235318

package maintenance

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sync/errgroup"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

const (
	// hcTrackPermille is how far two copies' lengths may differ when their
	// tracks are compared: one copy often lacks the opening credits or a
	// prologue. hcTitlePermille is the same when only the titles are.
	hcTrackPermille = 50
	hcTitlePermille = 30
	// hcMinTracks is the fewest different track lengths that identify a
	// recording. A book cut into equal pieces has one or two.
	hcMinTracks = 3
	// hcMinTitleKey is the shortest title that may be looked for in another.
	hcMinTitleKey = 6
	hcListedBatch = 1000
	hcListedReads = 4
	hcTrackSlack  = 1
)

// hcListedBook is what the fixer keeps of a book Audiobookshelf lists: enough
// to recognize the same recording under another title.
type hcListedBook struct {
	id, title, key string
	// cuts holds the offsets in key where a word of the title starts, and
	// key's length.
	cuts []int
	secs int
	// tracks holds the different lengths of its files, ascending.
	tracks []int
	// size is the file's size when the book is one file, else 0.
	size int64
}

// hcListed reads the files of every listed book with audio. The batches are
// disjoint and each worker writes only its own slot.
func hcListed(ctx context.Context, store OpsStore, cores []database.BookCore) ([]hcListedBook, error) {
	filter := database.ABSLibraryFilter()
	title := map[string]string{}
	var ids []string
	for i := range cores {
		if filter.MatchesCore(&cores[i]) {
			ids = append(ids, cores[i].ID)
			title[cores[i].ID] = cores[i].Title
		}
	}
	batches := slices.Collect(slices.Chunk(ids, hcListedBatch))
	parts := make([][]hcListedBook, len(batches))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(hcListedReads)
	for i, batch := range batches {
		g.Go(func() error {
			if err := gctx.Err(); err != nil {
				return err
			}
			files, err := store.GetBookFilesForIDsCore(batch)
			if err != nil {
				return fmt.Errorf("read the files of the listed books: %w", err)
			}
			for _, id := range batch {
				var secs []int
				var size int64
				for j := range files[id] {
					f := &files[id][j]
					if s, ok := f.DurationSec(); ok && !f.Missing {
						secs, size = append(secs, s), f.FileSize
					}
				}
				if len(secs) > 0 {
					parts[i] = append(parts[i], newHCListedBook(id, title[id], secs, size))
				}
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return slices.Concat(parts...), nil
}

func newHCListedBook(id, title string, secs []int, size int64) hcListedBook {
	b := hcListedBook{id: id, title: title}
	b.key, b.cuts = hcTitleWords(title)
	for _, s := range secs {
		b.secs += s
	}
	if len(secs) == 1 {
		b.size = size
	}
	slices.Sort(secs)
	b.tracks = slices.Compact(secs)
	return b
}

// hcAsListed is a hidden copy in the shape the listed books are kept in.
func hcAsListed(c *hcCopy) (hcListedBook, bool) {
	var secs []int
	var size int64
	for i := range c.present {
		if s, ok := c.present[i].DurationSec(); ok {
			secs, size = append(secs, s), c.present[i].FileSize
		}
	}
	return newHCListedBook(c.book.ID, c.book.Title, secs, size), len(secs) > 0
}

// hcListedElsewhere names a listed book that looks like the same recording as
// c, "" when there is none. The links between books need an equal title, and a
// copy listed as "Prologue" or "Ch01 <title>" has none: bringing c back beside
// it would list the book twice.
//
// It does not look inside a listed row that holds several books. A book found
// only there has no entry of its own.
func hcListedElsewhere(c *hcCopy, listed []hcListedBook) string {
	mine, ok := hcAsListed(c)
	if !ok {
		return ""
	}
	for i := range listed {
		if why := hcSameRecording(&mine, &listed[i]); why != "" {
			return fmt.Sprintf("Audiobookshelf already lists %s %q, which looks like this recording: %s", listed[i].id, listed[i].title, why)
		}
	}
	return ""
}

// hcSameRecording says why a and b look like one recording, "" when they do
// not or are the same row.
func hcSameRecording(a, b *hcListedBook) string {
	diff := max(a.secs-b.secs, b.secs-a.secs) * 1000
	switch {
	case a.id == b.id || diff > a.secs*hcTrackPermille:
		return ""
	case hcSameTracks(a.tracks, b.tracks):
		return "its tracks have the same lengths"
	case a.size > 0 && a.size == b.size && a.secs == b.secs:
		return "its file has the same length and size"
	case diff <= a.secs*hcTitlePermille && hcTitleWithin(a, b):
		return "it has the same length and a matching title"
	}
	return ""
}

// hcHoldSecondCopies holds every proposed row whose recording another proposed
// row brings back, keeping the longest copy. Two hidden copies under two titles
// are in two sets, and an apply writes sets side by side, so neither re-check
// would see the other.
func hcHoldSecondCopies(store OpsStore, rows []*repairs.Row) error {
	type proposal struct {
		row *repairs.Row
		as  hcListedBook
	}
	var all []proposal
	for _, r := range rows {
		if r == nil || r.Skipped != "" {
			continue
		}
		files, err := store.GetBookFiles(r.RowID)
		if err != nil {
			return fmt.Errorf("read files of %s: %w", r.RowID, err)
		}
		c := &hcCopy{book: &database.Book{ID: r.RowID, Title: r.Title}, present: smPresent(files)}
		if as, ok := hcAsListed(c); ok {
			all = append(all, proposal{r, as})
		}
	}
	slices.SortFunc(all, func(a, b proposal) int {
		return cmp.Or(cmp.Compare(b.as.secs, a.as.secs), cmp.Compare(a.as.id, b.as.id))
	})
	var kept []*hcListedBook
	for i := range all {
		why := ""
		for _, k := range kept {
			if why = hcSameRecording(&all[i].as, k); why != "" {
				*all[i].row = smHeld(*all[i].row, hcSkipSecondCopy,
					fmt.Sprintf("row %s brings back %q, which looks like this recording: %s", k.id, k.title, why))
				break
			}
		}
		if why == "" {
			kept = append(kept, &all[i].as)
		}
	}
	return nil
}

// hcSameTracks reports whether nine in ten of the shorter list's different
// track lengths are in the other, within a second.
func hcSameTracks(a, b []int) bool {
	if len(a) > len(b) {
		a, b = b, a
	}
	if len(a) < hcMinTracks {
		return false
	}
	hits := 0
	for _, s := range a {
		if i, _ := slices.BinarySearch(b, s-hcTrackSlack); i < len(b) && b[i] <= s+hcTrackSlack {
			hits++
		}
	}
	return hits >= hcMinTracks && hits*10 >= len(a)*9
}

// hcTitleWords is title's dcTitleKey and the offsets in it where a word starts,
// its length included. A word ends at a space or punctuation other than an
// apostrophe, between a letter and a digit, and before a capital inside a word
// ("Ch01TheGlassHarbor").
func hcTitleWords(title string) (string, []int) {
	key := dcTitleKey(title)
	if cut := dcLeadTrackRe.ReplaceAllString(title, ""); fbNorm(cut) != "" {
		title = cut
	}
	var cuts []int
	at, prev := 0, ' '
	for _, r := range title {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			letter := unicode.IsLetter(prev)
			if (!letter && !unicode.IsDigit(prev)) || letter != unicode.IsLetter(r) ||
				(unicode.IsLower(prev) && unicode.IsUpper(r)) {
				cuts = append(cuts, at)
			}
			at += utf8.RuneLen(unicode.ToLower(r))
			prev = r
		case r != '\'' && r != '’' && !unicode.IsMark(r):
			prev = ' '
		}
	}
	return key, append(cuts, at)
}

// hcTitleWithin reports whether the shorter title is in the longer one as whole
// words: "Monster" is not in "We Hunt Monsters 8".
func hcTitleWithin(a, b *hcListedBook) bool {
	if len(a.key) > len(b.key) {
		a, b = b, a
	}
	if len(a.key) < hcMinTitleKey {
		return false
	}
	for _, from := range b.cuts {
		if to := from + len(a.key); strings.HasPrefix(b.key[from:], a.key) && slices.Contains(b.cuts, to) {
			return true
		}
	}
	return false
}
