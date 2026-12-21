// file: internal/trackseq/timerange.go
// guid: da66a8e1-13e5-44fa-ab3e-badab0aa06e4

package trackseq

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// timeRangeRe is the name a splitting tool (mp3splt) gives a piece it cut:
// what the recording is called, then where the piece starts and ends in it.
// Minutes run past 59 ("728m"), the "h" field is HUNDREDTHS of a second, not
// hours, has one or two digits, and is left out when it is zero:
//
//	Outbound Flight_063m_07s_64h__126m_15s_28h
//	Lords of the Sith_000m_00s__059m_44s
var timeRangeRe = regexp.MustCompile(`(?i)^(.*?)[\s_\-]*(\d{2,4})m_([0-5]\d)s(?:_(\d{1,2})h)?__(\d{2,4})m_([0-5]\d)s(?:_(\d{1,2})h)?$`)

// timeRangePartRe reads the part number off the end of the name in front of
// the range ("...UnabPart2"). A recording delivered in parts restarts its
// clock in each one. No separator is required before "part": the names are
// often run together.
var timeRangePartRe = regexp.MustCompile(`(?i)^(.*?)[\s_\-]*(?:part|dis[ck]|(?:^|[^a-z])(?:cd|pt))[\s_\-.]*(\d{1,2})$`)

// TimeRange is a file stem read as "this stretch of that recording". Start and
// End are in hundredths of a second.
type TimeRange struct {
	Name       string
	Start, End int
}

// ParseTimeRange reads a filename stem as a splitting tool's piece. ok is
// false when the stem does not end in a time range or the range is empty or
// backwards.
func ParseTimeRange(stem string) (r TimeRange, ok bool) {
	m := timeRangeRe.FindStringSubmatch(strings.TrimSpace(stem))
	if m == nil {
		return TimeRange{}, false
	}
	at := func(i int) int {
		min, _ := strconv.Atoi(m[i])
		sec, _ := strconv.Atoi(m[i+1])
		hun, _ := strconv.Atoi(m[i+2]) // "" is 0
		return (min*60+sec)*100 + hun
	}
	r = TimeRange{Name: strings.TrimSpace(m[1]), Start: at(2), End: at(5)}
	return r, r.End > r.Start
}

// TimeRangeSet is one recording put back together from its pieces.
type TimeRangeSet struct {
	// Name is the recording's name as the files give it, without the range or
	// a part number; "" when the files are named by the range alone.
	Name string
	// Order holds indexes into the stems passed in, in playing order.
	Order []int
}

// GroupTimeRanges finds the recordings that stems are pieces of. A stem in no
// returned set is not a piece, or its set could not be proven.
//
// The range itself is the evidence, so no tag or duration is needed:
//
//   - Pieces with one name whose ranges never overlap are one recording. A
//     missing piece (a partial download) leaves a hole and does not split it.
//   - Pieces with no name at all must also run end to start without a hole:
//     nothing else ties them together.
//   - Overlapping ranges under one name are two cuts or two copies, and which
//     piece belongs to which is not knowable. Nothing is returned for them.
//   - Names equal but for a part number that runs from 1 without a gap are
//     the parts of one recording, played part by part.
func GroupTimeRanges(stems []string) []TimeRangeSet {
	type piece struct {
		idx int
		r   TimeRange
	}
	byName := map[string][]piece{}
	var names []string
	for i, s := range stems {
		r, ok := ParseTimeRange(s)
		if !ok {
			continue
		}
		k := strings.ToLower(r.Name)
		if _, seen := byName[k]; !seen {
			names = append(names, k)
		}
		byName[k] = append(byName[k], piece{i, r})
	}

	type part struct {
		n   int
		set TimeRangeSet
	}
	var out []TimeRangeSet
	parts := map[string][]part{}
	var bases []string
	for _, k := range names {
		ps := byName[k]
		slices.SortFunc(ps, func(a, b piece) int { return a.r.Start - b.r.Start })
		proven := true
		for i := 1; i < len(ps); i++ {
			prev, cur := ps[i-1].r, ps[i].r
			if cur.Start < prev.End || (k == "" && cur.Start != prev.End) {
				proven = false
				break
			}
		}
		if !proven {
			continue
		}
		set := TimeRangeSet{Name: ps[0].r.Name}
		for _, p := range ps {
			set.Order = append(set.Order, p.idx)
		}
		if m := timeRangePartRe.FindStringSubmatch(set.Name); m != nil && m[1] != "" {
			n, _ := strconv.Atoi(m[2])
			base := strings.ToLower(m[1])
			if _, seen := parts[base]; !seen {
				bases = append(bases, base)
			}
			parts[base] = append(parts[base], part{n, TimeRangeSet{Name: m[1], Order: set.Order}})
			continue
		}
		if len(set.Order) > 1 {
			out = append(out, set)
		}
	}
	for _, base := range bases {
		ps := parts[base]
		slices.SortFunc(ps, func(a, b part) int { return a.n - b.n })
		whole := TimeRangeSet{Name: ps[0].set.Name}
		contiguous := true
		for i, p := range ps {
			contiguous = contiguous && p.n == i+1
			whole.Order = append(whole.Order, p.set.Order...)
		}
		switch {
		case contiguous && len(whole.Order) > 1:
			out = append(out, whole)
		case !contiguous:
			// Parts 1 and 3, or part 2 alone: each stands by itself.
			for _, p := range ps {
				if len(p.set.Order) > 1 {
					out = append(out, p.set)
				}
			}
		}
	}
	return out
}
