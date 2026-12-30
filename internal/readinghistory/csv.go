// file: internal/readinghistory/csv.go
// guid: f78c07c7-65b5-49f3-8135-1d754760a9de

package readinghistory

import (
	"encoding/csv"
	"io"
	"strconv"
	"strings"
	"time"
)

var csvHeader = []string{"title", "authors", "series", "series_number", "narrators", "length_hours", "status",
	"finished_on", "last_activity_on", "progress_percent", "asin", "isbn", "source", "book_id",
	"my_rating", "my_story_rating", "my_performance_rating", "my_notes"}

// WriteCSV writes rows as a spreadsheet, dates as days in loc.
func WriteCSV(w io.Writer, rows []Row, loc *time.Location) error {
	cw := csv.NewWriter(w)
	if err := cw.Write(csvHeader); err != nil {
		return err
	}
	for _, r := range rows {
		number, hours := "", ""
		if r.SeriesNumber != nil {
			number = strconv.Itoa(*r.SeriesNumber)
		}
		if r.DurationSeconds != nil {
			hours = strconv.FormatFloat(float64(*r.DurationSeconds)/3600, 'f', 1, 64)
		}
		rec := []string{r.Title, strings.Join(r.Authors, "; "), r.Series, number, strings.Join(r.Narrators, "; "), hours, r.Status,
			day(r.FinishedAt, loc), day(r.LastActivityAt, loc), strconv.Itoa(r.ProgressPct), r.ASIN, r.ISBN, r.Source, r.BookID,
			"", "", "", ""}
		if my := r.Rating; my != nil {
			rec = append(rec[:len(rec)-4], stars(my.Overall), stars(my.Story), stars(my.Performance), my.Notes)
		}
		for i := range rec {
			rec[i] = plainCell(rec[i])
		}
		if err := cw.Write(rec); err != nil {
			return err
		}
	}
	cw.Flush()
	return cw.Error()
}

func stars(n *float64) string {
	if n == nil {
		return ""
	}
	return strconv.FormatFloat(*n, 'f', -1, 64)
}

func day(t *time.Time, loc *time.Location) string {
	if t == nil {
		return ""
	}
	return t.In(loc).Format(time.DateOnly)
}

// plainCell keeps a spreadsheet from running a title as a formula.
func plainCell(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		if _, err := strconv.ParseFloat(s, 64); err != nil {
			return "'" + s
		}
	}
	return s
}
