// file: internal/chapterverify/helpers_test.go
// version: 1.0.0
// guid: 1f6d3b82-9c47-4e05-a8d1-7b0e5c2a9f63
// last-edited: 2026-12-03

package chapterverify

import (
	"fmt"
	"sort"
)

// announce is one spoken heading in a synthetic book: when the narrator starts
// saying it and what the recogniser writes.
type announce struct {
	at   float64
	text string
	dur  float64 // 0 means 2.5 s
}

// render is the fake transcription worker: for each planned window it returns
// the segments of everything the narrator says inside it, clip-relative, with a
// line of narration after every heading.
func render(wins []Window, says []announce) []Transcript {
	sort.Slice(says, func(i, j int) bool { return says[i].at < says[j].at })
	var out []Transcript
	for _, w := range wins {
		t := Transcript{Window: w}
		for _, s := range says {
			d := s.dur
			if d == 0 {
				d = 2.5
			}
			if s.at < w.StartSec || s.at+d > w.EndSec {
				continue
			}
			t.Segments = append(t.Segments, Segment{Start: s.at - w.StartSec, End: s.at - w.StartSec + d, Text: s.text})
		}
		out = append(out, t)
	}
	return out
}

// narration is a line that is not a heading, said after each chapter start.
func narration(at float64) announce {
	return announce{at: at, dur: 4, text: "Bruce Wayne watched the city from the rooftop."}
}

// spelled is the test's own spelling of 1..100, independent of the grammar
// under test. sep is the joiner for compounds ("-" or " ").
func spelled(n int, sep string) string {
	units := []string{"", "one", "two", "three", "four", "five", "six", "seven", "eight", "nine",
		"ten", "eleven", "twelve", "thirteen", "fourteen", "fifteen", "sixteen", "seventeen", "eighteen", "nineteen"}
	tens := []string{"", "", "twenty", "thirty", "forty", "fifty", "sixty", "seventy", "eighty", "ninety"}
	switch {
	case n == 100:
		return "one hundred"
	case n < 20:
		return units[n]
	case n%10 == 0:
		return tens[n/10]
	default:
		return tens[n/10] + sep + units[n%10]
	}
}

// batmanChapters builds n chapters on a 300 s grid starting at 100 s, titled
// from a fixed list of Batman storylines.
func batmanChapters(n int) []Chapter {
	titles := []string{"The Long Halloween", "The Killing Joke", "A Death in the Family", "Year One",
		"Hush", "Knightfall", "The Court of Owls", "Under the Red Hood", "Dark Victory", "The Cult"}
	out := make([]Chapter, n)
	for i := range out {
		out[i] = Chapter{StartSec: 100 + 300*float64(i), Title: titles[i%len(titles)]}
	}
	return out
}

func numberedHeading(i int) string { return fmt.Sprintf("Chapter %s.", spelled(i+1, "-")) }
