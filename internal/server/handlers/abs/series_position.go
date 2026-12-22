// file: internal/server/handlers/abs/series_position.go
// guid: a8f10995-55cf-427e-a41c-61aa55f6f36c

package abs

import (
	"math"
	"regexp"
	"strconv"
	"strings"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// seriesRangeRe is a collected edition's position ("1-3", "4.5 - 6").
var seriesRangeRe = regexp.MustCompile(`^(\d+(?:\.\d+)?)\s*-\s*(\d+(?:\.\d+)?)$`)

// seriesSequence is the book's position in its series as Audiobookshelf shows
// it: a string (never a number, §1.7.2), or nil when there is none. order is
// the same position as a number, for sorting.
//
// Book.SeriesSequence is an int, so a novella at 1.5 cannot be stored there:
// a metadata apply keeps "1.5" in SeriesPositionRaw and leaves the int as it
// was, and a manual edit stores its whole part. A raw decimal therefore wins,
// as in audiobooks.bookSeriesPosition. A raw WHOLE number or range that
// disagrees with the int loses to it: every apply of a whole number writes
// both, so the int was changed later by something that left the raw behind.
// An int 0 with no raw value is no position, as in organizer and applygate.
func seriesSequence(b *database.Book) (text *string, order float64) {
	seq := b.SeriesSequence
	raw := ""
	if b.SeriesPositionRaw != nil {
		raw = strings.TrimSpace(*b.SeriesPositionRaw)
	}
	if raw != "" {
		first, s := raw, raw
		m := seriesRangeRe.FindStringSubmatch(raw)
		if m != nil {
			first, s = m[1], m[1]+"-"+m[2]
		}
		if v, err := strconv.ParseFloat(first, 64); err == nil && v >= 0 && !math.IsInf(v, 0) &&
			(seq == nil || float64(*seq) == math.Floor(v) || (m == nil && v != math.Floor(v))) {
			if m == nil {
				s = strconv.FormatFloat(v, 'f', -1, 64)
			}
			return &s, v
		}
	}
	if seq == nil || (*seq == 0 && raw == "") {
		return nil, 0
	}
	s := strconv.Itoa(*seq)
	return &s, float64(*seq)
}
