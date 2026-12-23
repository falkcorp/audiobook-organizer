// file: internal/plugins/maintenance/series_credit_rows.go
// guid: c5cf6e3f-d6a0-42f9-83a6-2f4310aa99cc

package maintenance

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/personname"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

// The second half of authorNamedSeriesFixer: series named after the narrator
// credit ("read by narrator", "A Shade Closer - Ellake - read by narrator").
// The text around the credit is nearly always the book's own title and
// author, so the link is cleared, not trimmed. A name that points at a series
// the library has, or that several differently titled books share, is held.

const (
	narratorCreditSeriesClass = "narrator_credit_series"

	ansSkipNamesSeries    = "skipped_names_a_series"
	ansSkipCreditUnproven = "skipped_credit_unproven"
)

// creditSeries is one series row whose name holds a narrator credit.
type creditSeries struct {
	series database.Series
	credit metadata.SeriesCredit
	// named says which real series the name may mean, "" when none. It is
	// decided at plan time from the whole series list and carried in the
	// row's state.
	named string
	// sameName are the ids of every series row with this name, this one
	// included: each author's books can have a row of their own.
	sameName []int
}

var seriesNameFillerRe = regexp.MustCompile(`(?i)^the\s+|\s+series$`)

// seriesNameKey folds a series name for comparison: no "The", no "Series",
// "&" read as "and".
func seriesNameKey(name string) string {
	n := strings.ReplaceAll(strings.TrimSpace(name), "&", " and ")
	return personname.LettersKey(seriesNameFillerRe.ReplaceAllString(n, ""))
}

// creditSeriesOf picks the credit-named rows out of all series.
func creditSeriesOf(all []database.Series) []creditSeries {
	var out []creditSeries
	real, sameName := map[string]string{}, map[string][]int{}
	for _, s := range all {
		if c, ok := metadata.ParseSeriesCredit(s.Name); ok {
			out = append(out, creditSeries{series: s, credit: c})
			k := seriesNameKey(s.Name)
			sameName[k] = append(sameName[k], s.ID)
		} else if k := seriesNameKey(s.Name); k != "" {
			real[k] = s.Name
		}
	}
	for i := range out {
		out[i].sameName = sameName[seriesNameKey(out[i].series.Name)]
		for _, guess := range append([]string{out[i].credit.Bracket}, out[i].credit.SeriesHints()...) {
			if name, ok := real[seriesNameKey(guess)]; ok {
				out[i].named = fmt.Sprintf("the name points at the series %q, which the library has", name)
				break
			}
		}
	}
	return out
}

// sharedByTitles reports whether the credit follows a plain name ("Harry
// Potter (Narrated by Stephen Fry)") that is the title of none of two or more
// differently titled books: then it may be a real series. Versions of one book
// are one book, and a title that is a credit itself is no title.
func (c creditSeries) sharedByTitles(books []database.BookCore) bool {
	before := personname.LettersKey(c.credit.Before)
	if before == "" || strings.Contains(c.credit.Before, " - ") {
		return false
	}
	titles, works := map[string]bool{}, map[string]bool{}
	for _, b := range books {
		k := personname.LettersKey(b.Title)
		if b.IsSoftDeleted() || k == before || metadata.IsCreditSeriesName(b.Title) {
			continue
		}
		titles[k] = true
		if b.VersionGroupID != nil && *b.VersionGroupID != "" {
			works[*b.VersionGroupID] = true
		} else {
			works[b.ID] = true
		}
	}
	return len(titles) >= 2 && len(works) >= 2
}

// provenBy reports whether book b shows the name is a credit: its title is
// the same text or a credit too, or the credit names its narrator.
func (c creditSeries) provenBy(b database.BookCore) bool {
	if c.credit.Certain() || personname.LettersKey(b.Title) == personname.LettersKey(c.series.Name) {
		return true
	}
	if t, ok := metadata.ParseSeriesCredit(b.Title); ok && t.Certain() {
		return true
	}
	return b.Narrator != nil && personname.NamesCredit(c.credit.Narrator, *b.Narrator)
}

// planCreditSeriesVia returns a row for every live book of one credit-named
// series, main version or not. members holds the books of every
// credit-named series.
func (f *authorNamedSeriesFixer) planCreditSeriesVia(st FixerStores, c creditSeries, members database.SeriesBooksMap) ([]repairs.Row, bool) {
	books := members[c.series.ID]
	if c.named == "" && c.credit.Before != "" {
		var sharing []database.BookCore
		for _, id := range c.sameName {
			sharing = append(sharing, members[id]...)
		}
		if c.sharedByTitles(sharing) {
			c.named = fmt.Sprintf("books with different titles share it, so %q may be a real series", c.credit.Before)
		}
	}
	var rows []repairs.Row
	live, applicable := 0, 0
	for _, b := range books {
		if b.IsSoftDeleted() {
			continue
		}
		live++
		r, err := f.evaluateCreditVia(st, b, c)
		if err != nil {
			r = repairs.Row{RowID: b.ID, BookIDs: []string{b.ID}, Title: b.Title, Skipped: "error",
				SkipReason: err.Error(), Reason: err.Error(), Risk: repairs.RiskReview}
			r.Fingerprint = ansFingerprint(r, "error")
		}
		if r.Applicable() {
			applicable++
		}
		rows = append(rows, r)
	}
	return rows, live > 0 && applicable == live
}

// evaluateCreditVia builds the row of book b in credit-named series c. Unlike
// an author-named series it does not hold a book whose metadata was applied
// or marked "no match": no review chose "read by narrator" as a series.
func (f *authorNamedSeriesFixer) evaluateCreditVia(st FixerStores, b database.BookCore, c creditSeries) (repairs.Row, error) {
	store := st.OpsStore()
	locked, err := database.LockedUserFields(store, b.ID)
	if err != nil {
		return repairs.Row{}, fmt.Errorf("read field locks of %s: %w", b.ID, err)
	}
	author := ""
	if b.AuthorID != nil {
		a, aerr := store.GetAuthorByID(*b.AuthorID)
		if aerr != nil {
			return repairs.Row{}, fmt.Errorf("read author %d: %w", *b.AuthorID, aerr)
		}
		if a != nil {
			author = a.Name
		}
	}
	state, err := json.Marshal(ansState{SeriesID: c.series.ID, Credit: true, Named: c.named})
	if err != nil {
		return repairs.Row{}, err
	}
	seq := intPtrString(b.SeriesSequence)
	r := repairs.Row{RowID: b.ID, BookIDs: []string{b.ID}, Title: b.Title, Author: author,
		Class: narratorCreditSeriesClass, Risk: repairs.RiskLow, State: state,
		Current:  map[string]string{"series": c.series.Name, "series_id": strconv.Itoa(c.series.ID), "series_sequence": seq},
		Evidence: []string{fmt.Sprintf("series row %d %q holds a narrator credit", c.series.ID, c.series.Name)},
	}
	isLocked := locked[database.FieldKeySeriesName] || locked[database.FieldKeySeriesPosition]
	switch {
	case isLocked:
		r.Skipped, r.SkipReason = junkSkipUserLocked, "the series is locked; it is never rewritten"
	case c.named != "":
		r.Skipped, r.SkipReason, r.Risk = ansSkipNamesSeries, c.named+"; held so the hint is not lost", repairs.RiskReview
	case !c.provenBy(b):
		r.Skipped, r.SkipReason, r.Risk = ansSkipCreditUnproven,
			"nothing on the book shows that the series name is a narrator credit", repairs.RiskReview
	}
	if r.Skipped != "" {
		r.Reason = r.SkipReason
	} else {
		r.Reason = fmt.Sprintf("the series %q is a narrator credit, not a series; the link and position are removed", c.series.Name)
		r.Proposed = map[string]string{"series": "", "series_id": "", "series_sequence": ""}
		r.Detail = &ansDecision{bookID: b.ID, seriesID: c.series.ID, seq: copyIntPtr(b.SeriesSequence)}
	}
	r.Fingerprint = ansFingerprint(r, strings.Join([]string{strconv.Itoa(c.series.ID), c.series.Name, seq, c.named,
		strconv.FormatBool(isLocked)}, "\n"))
	return r, nil
}
