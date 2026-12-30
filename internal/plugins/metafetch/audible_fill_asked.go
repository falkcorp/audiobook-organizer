// file: internal/plugins/metafetch/audible_fill_asked.go
// guid: ce3d4607-d6f9-46f8-adee-6fe8b73fb8ef

package metafetch

// What a book was already asked for. Most books keep a blank Audible cannot
// fill (a subtitle, an ISBN), so without a memory every scheduled audible-fill
// run would ask Audible about most of the library again. A live run records
// what it asked; the next one skips the book until something about it changes
// or audibleFillAskAgain has passed.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
)

const (
	// fillAskedKeyPrefix is the marker's raw key family, in asin-backfill's
	// miss-marker family (resource asin_misses).
	fillAskedKeyPrefix = "asinbackfill:filled:"

	// audibleFillAskAgain is how long an answer holds: Audible adds details to
	// a product over time. It is asin-backfill's default retry window.
	audibleFillAskAgain = 30 * 24 * time.Hour
)

func fillAskedKey(bookID string) string { return fillAskedKeyPrefix + bookID }

// fillAskedMarker is the stored answer.
type fillAskedMarker struct {
	At time.Time `json:"at"`
	// For is fillQuestion at the time: another ASIN, title, author, narrator or
	// length is another question.
	For string `json:"for"`
	// Fields is what was blank then. A blank that is not in it is new.
	Fields []string `json:"fields"`
}

// fillQuestion identifies what Audible's answer for a book rests on.
func fillQuestion(b *database.Book, title string, authors []string) string {
	sec := 0
	if b.Duration != nil {
		sec = *b.Duration
	}
	names := slices.Sorted(slices.Values(authors))
	asin, narrator := deref(b.ASIN), deref(b.Narrator)
	sum := sha256.Sum256([]byte(strings.Join(append([]string{strings.ToUpper(strings.TrimSpace(asin)), title, narrator, strconv.Itoa(sec)}, names...), "\x00")))
	return hex.EncodeToString(sum[:8])
}

// asked reports whether the book's open fields were all asked about recently.
func (r *audibleFillRun) asked(bookID, question string, open []fillField) (bool, error) {
	raw, err := r.store.GetRaw(fillAskedKey(bookID))
	if err != nil || len(raw) == 0 {
		return false, err
	}
	var m fillAskedMarker
	// A malformed marker reads as absent: the book is asked again.
	// A book that lacks nothing has nothing to wait for, so its answer stands.
	if json.Unmarshal(raw, &m) != nil || m.For != question || (len(open) > 0 && time.Since(m.At) >= audibleFillAskAgain) {
		return false, nil
	}
	return !slices.ContainsFunc(open, func(f fillField) bool { return !slices.Contains(m.Fields, f.key) }), nil
}

// markAsked records that Audible answered for the open fields. A failed write
// only means the book is asked again next run.
func (r *audibleFillRun) markAsked(bookID, question string, open []fillField) {
	if r.dry {
		return
	}
	m := fillAskedMarker{At: time.Now().UTC(), For: question}
	for _, f := range open {
		m.Fields = append(m.Fields, f.key)
	}
	data, err := json.Marshal(m)
	if err == nil {
		err = r.raw.SetRawASINMiss(fillAskedKey(bookID), data)
	}
	if err != nil {
		r.log.Warn("recording what the book was asked for failed (it is asked again next run): book_id=%s err=%s",
			logger.SanitizeLogValue(bookID), logger.SanitizeLogValue(err.Error()))
	}
}

// clearedByPerson reports whether the newest change of the field took a value
// away on purpose: an undo, or a person clearing it. A run nobody started does
// not put such a value back.
func (r *audibleFillRun) clearedByPerson(bookID string, f fillField) (bool, error) {
	var newest *database.MetadataChangeRecord
	for _, name := range f.historyNames() {
		rows, err := r.store.GetMetadataChangeHistory(bookID, name, 1)
		if err != nil {
			return false, err
		}
		if len(rows) > 0 && (newest == nil || rows[0].ChangedAt.After(newest.ChangedAt)) {
			newest = &rows[0]
		}
	}
	return newest != nil && (newest.ChangeType == metafetch.ChangeTypeApplyUndo || newest.ChangeType == "clear"), nil
}
