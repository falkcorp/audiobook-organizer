// file: internal/transcribe/segments.go
// version: 1.0.0
// guid: 5b0e7d2c-4a91-4c68-9f3e-8d1a6c2b7e45
// last-edited: 2026-12-03

package transcribe

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strings"
)

// Segment is one stretch of recognised speech from a transcribed clip. Start and
// End are seconds from the START OF THE CLIP the worker transcribed, never from
// the start of the book: for a path job with a Window, add Window.Offset to get
// the book's timeline.
//
// The field set and order match chapterverify.Segment on purpose, so the job
// that feeds a transcript to the boundary matcher converts one to the other
// with a plain type conversion. This package does not import chapterverify.
type Segment struct {
	Start float64 `json:"start"`
	End   float64 `json:"end"`
	Text  string  `json:"text"`
}

// decodeSegments reads the "segments" value of one worker result.
//
//   - raw absent or JSON null: ([]Segment(nil), false, ""). The worker does not
//     report segments (an older worker, or a job that did not ask for them);
//     that is "not known", not "no speech".
//   - a well-formed array, including []: (segments, true, ""). An empty array is
//     a clip with no recognised speech, and the returned slice is non-nil so
//     the two cases stay distinguishable even where only the slice is kept.
//   - anything else: (nil, false, reason). One bad segment (a non-numeric or
//     negative time, an end before its start, a missing field, a time too large
//     for a float) makes the WHOLE list unusable rather than dropping that one
//     entry, because a boundary check that silently lost the segment holding the
//     announcement would read it as "no announcement here". The transcript text
//     of the result is unaffected and the caller decides what a result without
//     segments means; the reason is for the log and BatchResult.SegmentsProblem.
//
// A malformed list never fails the batch: the caller keeps the result.
func decodeSegments(raw json.RawMessage) (segs []Segment, reported bool, problem string) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, false, ""
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, false, "segments is not an array"
	}
	segs = make([]Segment, 0, len(items))
	for i, item := range items {
		var w struct {
			Start *float64 `json:"start"`
			End   *float64 `json:"end"`
			Text  *string  `json:"text"`
		}
		if err := json.Unmarshal(item, &w); err != nil {
			return nil, false, fmt.Sprintf("segment %d: %v", i, err)
		}
		switch {
		case w.Start == nil || w.End == nil || w.Text == nil:
			return nil, false, fmt.Sprintf("segment %d: start, end and text are all required", i)
		case math.IsNaN(*w.Start) || math.IsInf(*w.Start, 0) || math.IsNaN(*w.End) || math.IsInf(*w.End, 0):
			return nil, false, fmt.Sprintf("segment %d: time is not finite", i)
		case *w.Start < 0:
			return nil, false, fmt.Sprintf("segment %d: start %v is negative", i, *w.Start)
		case *w.End < *w.Start:
			return nil, false, fmt.Sprintf("segment %d: end %v is before start %v", i, *w.End, *w.Start)
		}
		segs = append(segs, Segment{Start: *w.Start, End: *w.End, Text: strings.TrimSpace(*w.Text)})
	}
	return segs, true, ""
}

// reconcileSegments rejects a segments list that contradicts the transcript it
// came with: a well-formed EMPTY list next to non-empty text. Recognised speech
// has at least one segment, so the pair means the worker lost its segments (a
// worker that dropped every unusable one before this check existed would send
// exactly this) and an empty list read as "no speech" would tell a boundary check
// there is no announcement. The result is then "not reported" with the reason in
// SegmentsProblem, like a malformed list; the text is untouched.
func reconcileSegments(r *BatchResult) {
	if r.SegmentsReported && len(r.Segments) == 0 && strings.TrimSpace(r.Text) != "" {
		r.Segments, r.SegmentsReported = nil, false
		r.SegmentsProblem = "segments is empty but the transcript has text"
	}
}
