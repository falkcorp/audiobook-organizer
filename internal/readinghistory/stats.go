// file: internal/readinghistory/stats.go
// guid: 5b0f6f0e-6a3f-4c1b-9b64-2f3c3f8f0a17

package readinghistory

import (
	"cmp"
	"slices"
	"strings"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

const (
	statsTop    = 10
	statsRecent = 10
)

// Stats sums up a history. It is made only of what is stored: no listening
// sessions are kept, so there is no time per day.
type Stats struct {
	Finished   int `json:"finished"`
	InProgress int `json:"in_progress"`
	Abandoned  int `json:"abandoned"`
	// FinishedElsewhere is the part of Finished that was read outside the library.
	FinishedElsewhere int `json:"finished_elsewhere"`
	// HeardSeconds is how much audio the person got through: a finished book's
	// whole length and the reached share of any other. A second listen adds
	// nothing.
	HeardSeconds int64 `json:"heard_seconds"`
	// UnknownLength counts books HeardSeconds leaves out for want of a length.
	UnknownLength int `json:"unknown_length"`
	// ByMonth and ByYear count finishes, oldest first, with the empty periods
	// between two others filled in. Undated finishes are in neither.
	ByMonth []Count `json:"by_month"`
	ByYear  []Count `json:"by_year"`
	Undated int     `json:"undated"`
	// The most finished authors, narrators and series.
	TopAuthors   []Count `json:"top_authors"`
	TopNarrators []Count `json:"top_narrators"`
	TopSeries    []Count `json:"top_series"`
	// Recent is the books last listened to, newest first.
	Recent       []Row `json:"recent"`
	MissingBooks int   `json:"missing_books"`
	Unreadable   int   `json:"unreadable"`
}

// Count is a name (or a period: 2026-01, 2026) and how many books it has.
type Count struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

// StatsStatuses are the statuses a history needs for Summarize.
var StatsStatuses = []string{
	database.UserBookStatusFinished,
	database.UserBookStatusInProgress,
	database.UserBookStatusAbandoned,
}

// Summarize counts res, its months and years being those of loc.
func Summarize(res *Result, loc *time.Location) Stats {
	st := Stats{Undated: res.Undated, MissingBooks: res.MissingBooks, Unreadable: res.Unreadable}
	months, years := map[string]int{}, map[string]int{}
	authors, narrators, series := tally{}, tally{}, tally{}
	for _, r := range res.Rows {
		finished := r.Status == database.UserBookStatusFinished
		switch {
		case finished:
			st.Finished++
			if r.Source == SourceElsewhere {
				st.FinishedElsewhere++
			}
			authors.add(r.Authors...)
			narrators.add(r.Narrators...)
			series.add(r.Series)
			if r.FinishedAt != nil {
				at := r.FinishedAt.In(loc)
				months[at.Format("2006-01")]++
				years[at.Format("2006")]++
			}
		case r.Status == database.UserBookStatusInProgress:
			st.InProgress++
		case r.Status == database.UserBookStatusAbandoned:
			st.Abandoned++
		}
		switch {
		case r.DurationSeconds == nil || *r.DurationSeconds <= 0:
			st.UnknownLength++
		case finished:
			st.HeardSeconds += int64(*r.DurationSeconds)
		default:
			st.HeardSeconds += int64(*r.DurationSeconds) * int64(min(max(r.ProgressPct, 0), 100)) / 100
		}
	}
	st.ByMonth = periods(months, "2006-01", 0, 1)
	st.ByYear = periods(years, "2006", 1, 0)
	st.TopAuthors, st.TopNarrators, st.TopSeries = authors.top(), narrators.top(), series.top()

	st.Recent = slices.DeleteFunc(slices.Clone(res.Rows), func(r Row) bool { return r.LastActivityAt == nil })
	slices.SortStableFunc(st.Recent, func(a, b Row) int { return later(a.LastActivityAt, b.LastActivityAt) })
	st.Recent = append([]Row{}, st.Recent[:min(len(st.Recent), statsRecent)]...)
	return st
}

// maxPeriods stops one absurd date (year 1) from filling in centuries.
const maxPeriods = 1200

// periods lists got from its first to its last period, the empty ones as 0.
func periods(got map[string]int, layout string, years, months int) []Count {
	out := []Count{}
	keys := make([]string, 0, len(got))
	for k := range got {
		keys = append(keys, k)
	}
	if len(keys) == 0 {
		return out
	}
	slices.Sort(keys)
	last := keys[len(keys)-1]
	at, err := time.Parse(layout, keys[0])
	for n := 0; err == nil && n < maxPeriods; n++ {
		k := at.Format(layout)
		out = append(out, Count{k, got[k]})
		if k >= last {
			return out
		}
		at = at.AddDate(years, months, 0)
	}
	out = out[:0]
	for _, k := range keys {
		out = append(out, Count{k, got[k]})
	}
	return out
}

// tally counts names, whatever their letter case; the first spelling is shown.
type tally map[string]*Count

func (t tally) add(names ...string) {
	seen := map[string]bool{}
	for _, n := range names {
		n = strings.TrimSpace(n)
		k := strings.ToLower(n)
		if n == "" || seen[k] {
			continue
		}
		seen[k] = true
		if t[k] == nil {
			t[k] = &Count{Name: n}
		}
		t[k].Count++
	}
}

func (t tally) top() []Count {
	out := make([]Count, 0, len(t))
	for _, c := range t {
		out = append(out, *c)
	}
	slices.SortFunc(out, func(a, b Count) int {
		return cmp.Or(cmp.Compare(b.Count, a.Count), cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)))
	})
	return out[:min(len(out), statsTop)]
}
