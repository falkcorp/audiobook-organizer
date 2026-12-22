// file: core/tasks/summary.go
// guid: 87a3a1f8-d282-4121-82d8-2a30f649df94

package tasks

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
)

// SummaryPrefix opens the status line a finished run leaves as its summary
// (Progress.Summary). A client reads a completed run's status line as "what
// this run did" only when it starts with this prefix: any other line is the
// last item or phase the run reported, not a summary.
const SummaryPrefix = "complete: "

// maxSummaryParts caps the counts an automatic summary lists.
const maxSummaryParts = 8

// Summary sets the run's closing status line: what the finished run did, in
// one plain phrase ("no update found", "found ASINs for 84 of 84 books"). It
// is a Note, so it is also a log line. Call it last: a later Note or item
// label replaces it. An empty msg does nothing. The runner calls it with
// ResultSummary of what Run, Finish or the batch and fixer runners return,
// unless the run already called it: a kind calls it only to say something its
// result cannot (a batch id, "dry run", the model it targeted), and the
// runner then leaves that line alone.
func (p *Progress) Summary(msg string) {
	if msg = strings.TrimSpace(msg); msg != "" {
		p.h.Note(SummaryPrefix + msg)
		if p.summarized != nil {
			p.summarized.Store(true)
		}
	}
}

// ResultSummarizer is a result type that says in one phrase what its run did.
// Implement it on a kind's result when the automatic summary (its non-zero
// counts, by JSON name) would not read well, or when the outcome is not a
// count ("no update found"). An empty answer leaves the run without one.
type ResultSummarizer interface {
	RunSummary() string
}

// ResultSummary is the phrase the runner shows under a finished run for its
// result r: r.RunSummary() when r implements ResultSummarizer, otherwise its
// non-zero whole-number fields and counters as "matched written 84, no match
// 3" (at most maxSummaryParts, JSON names with _ and - as spaces), or all of
// them when every one is zero ("removed 0"), otherwise "".
func ResultSummary(r any) string {
	if s, ok := r.(ResultSummarizer); ok {
		return strings.TrimSpace(s.RunSummary())
	}
	var parts []string
	countParts(reflect.ValueOf(r), &parts, 0, false)
	if len(parts) == 0 {
		// Every count is zero: say so ("removed 0") rather than nothing, so
		// a run that found nothing to do reads differently from one that
		// reports no counts at all.
		countParts(reflect.ValueOf(r), &parts, 0, true)
	}
	if len(parts) > maxSummaryParts {
		parts = append(parts[:maxSummaryParts], "…")
	}
	return strings.Join(parts, ", ")
}

// ClosingSummary overrides the automatic count summary, including when
// a task returns an error. Call it after the workers have stopped.
func (rc *RC) ClosingSummary(msg string) {
	rc.closingSummary = msg
	rc.Progress().Summary(msg)
}

// SuccessSummary stages a phrase for a successful return. Use it after workers
// stop when deferred cleanup can still fail or replace the last progress line.
// An explicit Progress.Summary takes precedence.
func (rc *RC) SuccessSummary(msg string) {
	rc.successSummary = strings.TrimSpace(msg)
}

// summarize sets rc's summary from r (ResultSummary).
func summarize(rc *RC, r any) {
	if rc == nil || rc.h == nil || rc.closingSummary != "" {
		return
	}
	if rc.summarized != nil && rc.summarized.Load() {
		return
	}
	if rc.successSummary != "" {
		if rc.ctx == nil || !rc.Canceled() {
			rc.Progress().Summary(rc.successSummary)
		}
		return
	}
	rc.Progress().Summary(ResultSummary(r))
}

// countParts appends v's non-zero counts (every count, zeros too, when
// zeros is set). It follows pointers, embedded
// structs and one level of named struct fields' maps (Counters), and ignores
// strings, bools, floats, slices and everything unexported.
func countParts(v reflect.Value, parts *[]string, depth int, zeros bool) {
	for v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface {
		if v.IsNil() {
			return
		}
		v = v.Elem()
	}
	switch v.Kind() {
	case reflect.Struct:
		t := v.Type()
		for i := range t.NumField() {
			f := t.Field(i)
			if !f.IsExported() {
				continue
			}
			name, skip := summaryName(f)
			if skip {
				continue
			}
			fv := v.Field(i)
			switch {
			case f.Anonymous && depth < 2:
				countParts(fv, parts, depth+1, zeros)
			case fv.Kind() == reflect.Map && depth < 2:
				countParts(fv, parts, depth+1, zeros)
			default:
				if n, ok := wholeNumber(fv); ok && (n != 0 || zeros) {
					*parts = append(*parts, fmt.Sprintf("%s %d", name, n))
				}
			}
		}
	case reflect.Map:
		if v.Type().Key().Kind() != reflect.String {
			return
		}
		keys := make([]string, 0, v.Len())
		for _, k := range v.MapKeys() {
			keys = append(keys, k.String())
		}
		slices.Sort(keys)
		for _, k := range keys {
			if n, ok := wholeNumber(v.MapIndex(reflect.ValueOf(k).Convert(v.Type().Key()))); ok && (n != 0 || zeros) {
				*parts = append(*parts, fmt.Sprintf("%s %d", humanName(k), n))
			}
		}
	}
}

// summaryName is f's label (its JSON name, else its Go name) and whether it
// is left out (json:"-" or summary:"-").
func summaryName(f reflect.StructField) (string, bool) {
	if f.Tag.Get("summary") == "-" {
		return "", true
	}
	name := f.Name
	if tag, _, _ := strings.Cut(f.Tag.Get("json"), ","); tag == "-" {
		return "", true
	} else if tag != "" {
		name = tag
	}
	return humanName(name), false
}

// humanName turns a JSON or counter name into words: "skipped_no_author" and
// "skipped-no-author" read "skipped no author".
func humanName(s string) string {
	return strings.Join(strings.FieldsFunc(s, func(r rune) bool { return r == '_' || r == '-' }), " ")
}

// wholeNumber is v as an int64 when v is a plain integer (not a type with its
// own String, such as time.Duration, whose number means nothing on its own).
func wholeNumber(v reflect.Value) (int64, bool) {
	if !v.IsValid() {
		return 0, false
	}
	if v.Kind() == reflect.Interface {
		if v.IsNil() {
			return 0, false
		}
		v = v.Elem()
	}
	if v.Type().Implements(reflect.TypeFor[fmt.Stringer]()) {
		return 0, false
	}
	switch v.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return v.Int(), true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return int64(v.Uint()), true //nolint:gosec // a count; overflow would need 2^63 items
	}
	return 0, false
}

// RunSummary is a batch's own summary when it has no Finish: how many items
// it went through and how many failed or were skipped, then its counters.
func (s Summary) RunSummary() string {
	return itemsPhrase(s.Done, s.Total, s.Failed, s.Skipped, s.Counters)
}

// RunSummary is a RunItems loop's result as a phrase, for a Task that returns
// it as is.
func (r ItemsResult) RunSummary() string {
	return itemsPhrase(r.Done, 0, r.Failed, r.Skipped, r.Counters)
}

func itemsPhrase(done, total, failed, skipped int64, counters map[string]int64) string {
	var parts []string
	if total > 0 {
		parts = append(parts, fmt.Sprintf("%d of %d items done", done, total))
	} else {
		parts = append(parts, fmt.Sprintf("%d items done", done))
	}
	if failed > 0 {
		parts = append(parts, fmt.Sprintf("%d failed", failed))
	}
	if skipped > 0 {
		parts = append(parts, fmt.Sprintf("%d skipped", skipped))
	}
	countParts(reflect.ValueOf(counters), &parts, 1, false)
	if len(parts) > maxSummaryParts {
		parts = append(parts[:maxSummaryParts], "…")
	}
	return strings.Join(parts, ", ")
}
