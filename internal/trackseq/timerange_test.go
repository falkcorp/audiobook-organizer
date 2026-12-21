// file: internal/trackseq/timerange_test.go
// guid: 5fa51451-3422-4ab9-8421-2513c6c6ead5

package trackseq

import (
	"reflect"
	"testing"
)

func TestParseTimeRange(t *testing.T) {
	for _, c := range []struct {
		stem       string
		name       string
		start, end int
		ok         bool
	}{
		{"000m_00s__056m_16s_43h", "", 0, 337643, true},
		{"Outbound Flight_063m_07s_64h__126m_15s_28h", "Outbound Flight", 378764, 757528, true},
		{"Lords of the Sith_000m_00s__059m_44s", "Lords of the Sith", 0, 358400, true},
		{"Path Of Destruction (Book 1) [Unabridged]_607m_06s_40h__667m_49s_4h", "Path Of Destruction (Book 1) [Unabridged]", 3642640, 4006904, true},
		{"StarWarsTheForceUnleashedIIUnabPart2_000m_00s__032m_57s_48h", "StarWarsTheForceUnleashedIIUnabPart2", 0, 197748, true},
		{"056m_16s_43h__000m_00s", "", 337643, 0, false}, // backwards
		{"Lords of the Sith_418m_07s_99h", "", 0, 0, false},
		{"000m_00s__056m_16s_43h - Unknown Author", "", 0, 0, false},
		{"1984", "", 0, 0, false},
	} {
		r, ok := ParseTimeRange(c.stem)
		if ok != c.ok || (ok && (r != TimeRange{c.name, c.start, c.end})) {
			t.Errorf("ParseTimeRange(%q) = %+v, %v", c.stem, r, ok)
		}
	}
}

func TestGroupTimeRanges(t *testing.T) {
	for _, c := range []struct {
		name  string
		stems []string
		want  []TimeRangeSet
	}{
		{"pieces in playing order", []string{"Hush_100m_00s__200m_00s", "Hush_000m_00s__100m_00s"},
			[]TimeRangeSet{{"Hush", []int{1, 0}}}},
		{"a missing piece leaves one book", []string{"Hush_000m_00s__010m_00s", "Hush_020m_00s__030m_00s"},
			[]TimeRangeSet{{"Hush", []int{0, 1}}}},
		{"two recordings", []string{"Hush_000m_00s__010m_00s", "Zero Year_000m_00s__011m_00s", "Hush_010m_00s__020m_00s", "Zero Year_011m_00s__022m_00s"},
			[]TimeRangeSet{{"Hush", []int{0, 2}}, {"Zero Year", []int{1, 3}}}},
		{"parts restart the clock", []string{"HushPart2_000m_00s__010m_00s", "HushPart1_000m_00s__012m_00s", "HushPart1_012m_00s__024m_00s"},
			[]TimeRangeSet{{"Hush", []int{1, 2, 0}}}},
		{"parts with a hole stay apart", []string{"Hush Part 1_000m_00s__012m_00s", "Hush Part 1_012m_00s__024m_00s", "Hush Part 3_000m_00s__010m_00s"},
			[]TimeRangeSet{{"Hush", []int{0, 1}}}},
		{"overlapping cuts are not guessed at", []string{"Hush_000m_00s__010m_00s", "Hush_000m_00s__012m_00s", "Hush_010m_00s__020m_00s"}, nil},
		{"unnamed pieces must join up", []string{"000m_00s__010m_00s", "010m_00s__020m_00s"},
			[]TimeRangeSet{{"", []int{0, 1}}}},
		{"unnamed pieces with a hole", []string{"000m_00s__010m_00s", "015m_00s__020m_00s"}, nil},
		{"one piece alone", []string{"Hush_000m_00s__010m_00s", "Dark Victory"}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := GroupTimeRanges(c.stems); !reflect.DeepEqual(got, c.want) {
				t.Errorf("got %+v\nwant %+v", got, c.want)
			}
		})
	}
}
