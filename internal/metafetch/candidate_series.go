// file: internal/metafetch/candidate_series.go
// guid: 6c17a489-79b5-42f2-b3d5-84287c65b856

package metafetch

import (
	"encoding/json"

	"github.com/falkcorp/audiobook-organizer/internal/metadata"
)

// UnmarshalJSON decodes a candidate and then moves a book position that a
// provider baked into the series name ("Mistborn, Book 3", "Discworld 05",
// "Nameless Sovereign #5") into its own field (splitCandidateSeries).
//
// 🔑 Why here and not at each reader: cached candidates are stored as raw JSON
// and decoded in a dozen places (review lane, phone Apply queue, batch apply,
// pin check, op results), and the apply dialogs show what those decodes give
// them. The apply has always split the name (NormalizeMetaSeries), but every
// screen before it showed "Series: Mistborn, Book 3" with no position, so the
// owner could neither see nor deselect the number on its own. Doing it at the
// one decode every reader shares means the review list's candidate_hash and the
// apply's pin check (CandidateHash, both re-marshal the decoded struct) still
// hash the same value, and rows cached before this change are split too.
//
// Only the series fields change. The title is left exactly as the provider sent
// it: NormalizeMetaSeries still owns title rewrites, at apply time.
func (c *MetadataCandidate) UnmarshalJSON(b []byte) error {
	type plain MetadataCandidate
	var p plain
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	*c = MetadataCandidate(p)
	c.Series, c.SeriesPosition = splitCandidateSeries(c.Series, c.SeriesPosition, c.Title)
	c.SeriesSecondary, c.SeriesSecondaryPosition = splitCandidateSeries(c.SeriesSecondary, c.SeriesSecondaryPosition, c.Title)
	return nil
}

// splitCandidateSeries returns the series name with any embedded book position
// removed, and the position: the provider's own position when it sent one, else
// the number lifted out of the name. It applies the same rules as the apply's
// NormalizeMetaSeries (StripSeriesContamination, then the ", Book N" pattern)
// so the field the owner ticks in an apply dialog is the field the apply
// writes. A name the rules decline (flagged, junk base like "Disc 3") comes
// back unchanged. title is the candidate's book title: a series that IS the
// title ("Fahrenheit 451") keeps its number.
func splitCandidateSeries(series, position, title string) (string, string) {
	if series == "" {
		return series, position
	}
	c := metadata.StripSeriesContamination(series, title)
	if !c.Flag && c.Changed(series) {
		series = c.Name
		if position == "" {
			position = c.Position
		}
	}
	if s, p, _ := ParseSeriesFromTitle(series); s != "" {
		series = s
		if position == "" {
			position = p
		}
	}
	return series, position
}
