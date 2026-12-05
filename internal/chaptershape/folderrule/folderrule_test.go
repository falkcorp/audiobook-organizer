// file: internal/chaptershape/folderrule/folderrule_test.go
// version: 1.0.0
// guid: 8d3a5c17-6e2b-4f90-b4a1-0c7e92d5f386
// last-edited: 2026-12-03

package folderrule

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

// bat names n chapter files "NN - <Batman title>.mp3", starting at first.
func bat(first, n int) []string {
	titles := []string{"The Bat Signal", "Crime Alley", "Ace Chemicals", "The Long Halloween", "Arkham Asylum",
		"Court of Owls", "Knightfall", "No Mans Land", "Hush", "Year One"}
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("%02d - %s %d.mp3", first+i, titles[i%len(titles)], i)
	}
	return out
}

// known is a Durations over durations the test already holds.
func known(durSec []int) Durations {
	return func() ([]int, error) { return durSec, nil }
}

func shortDurs(n int) []int {
	d := make([]int, n)
	for i := range d {
		d[i] = 600
	}
	return d
}

func judge(t *testing.T, f Folder, durs []int) Verdict {
	t.Helper()
	v, err := FolderChapterBook(f, known(durs))
	require.NoError(t, err)
	return v
}

func TestFolderChapterBook_numbering(t *testing.T) {
	pairNames := func(discs, tracks int) []string {
		var out []string
		for d := 1; d <= discs; d++ {
			for tr := 1; tr <= tracks; tr++ {
				out = append(out, fmt.Sprintf("%02d-%02d Gotham Chapter %d.mp3", d, tr, tr))
			}
		}
		return out
	}
	cases := []struct {
		name  string
		names []string
		ok    bool
		why   string // substring of Why when !ok
		pairs bool
	}{
		{"from one", bat(1, 5), true, "", false},
		{"from zero", bat(0, 5), true, "", false},
		{"three files is the least", bat(1, 3), true, "", false},
		{"two files is too few", bat(1, 2), false, "fewer than 3", false},
		{"250 files is the most", bat(1, 250), true, "", false},
		{"251 files is too many", bat(1, 251), false, "more than 250", false},
		{"a gap", append(bat(1, 3), "05 - Joker.mp3"), false, "without a gap", false},
		{"starts at two", bat(2, 5), false, "without a gap", false},
		{"a year shelf", []string{"1997 - Batman Begins.mp3", "1998 - The Dark Knight.mp3", "1999 - Rises.mp3"}, false, "without a gap", false},
		{"duplicate position", []string{"01 - Joker.mp3", "02 - Riddler.mp3", "02 - Penguin.mp3"}, false, "without a gap", false},
		{"a file without an index", append(bat(1, 4), "Bonus Interview.mp3"), false, "does not open with a chapter number", false},
		{"disc-track pairs", pairNames(3, 4), true, "", true},
		{"disc-track pairs with a gap in a disc", append(pairNames(1, 3), "01-05 Gotham.mp3"), false, "disc 1", false},
		{"disc-track pairs with a missing disc", []string{"01-01 A.mp3", "01-02 B.mp3", "03-01 C.mp3", "03-02 D.mp3"}, false, "discs", false},
		{"pairs mixed with single indices", append(pairNames(1, 3), "04 - Bane.mp3"), false, "disc-track pairs and some single", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v := judge(t, Folder{Names: c.names}, shortDurs(len(c.names)))
			require.Equal(t, c.ok, v.OK, v.Why)
			if c.ok {
				require.Len(t, v.Order, len(c.names))
				require.Equal(t, c.pairs, v.DiscTrackPairs)
				require.Equal(t, 600, v.MedianSec)
				return
			}
			require.Contains(t, v.Why, c.why)
		})
	}
}

func TestFolderChapterBook_orderIsDiscFirstThenNumber(t *testing.T) {
	names := []string{"02-01 Arkham.mp3", "01-02 Crime Alley.mp3", "02-02 Hush.mp3", "01-01 Bat Signal.mp3"}
	v := judge(t, Folder{Names: names}, shortDurs(4))
	require.True(t, v.OK, v.Why)
	var got []string
	for _, i := range v.Order {
		got = append(got, names[i])
	}
	require.Equal(t, []string{"01-01 Bat Signal.mp3", "01-02 Crime Alley.mp3", "02-01 Arkham.mp3", "02-02 Hush.mp3"}, got)

	// Single indices sort numerically, not as text: 10 follows 9.
	names = []string{"10 - Hush.mp3", "2 - Joker.mp3", "1 - Bat Signal.mp3", "3 - Riddler.mp3", "4 - Penguin.mp3",
		"5 - Bane.mp3", "6 - Ra's.mp3", "7 - Scarecrow.mp3", "8 - Clayface.mp3", "9 - Catwoman.mp3"}
	v = judge(t, Folder{Names: names}, shortDurs(len(names)))
	require.True(t, v.OK, v.Why)
	require.Equal(t, "1 - Bat Signal.mp3", names[v.Order[0]])
	require.Equal(t, "10 - Hush.mp3", names[v.Order[9]])
}

func TestFolderChapterBook_albumAndPlaylist(t *testing.T) {
	names := bat(1, 6)
	durs := shortDurs(6)
	require.True(t, judge(t, Folder{Names: names, AlbumTagged: 6, AlbumKinds: 1}, durs).OK, "unanimous album")
	require.True(t, judge(t, Folder{Names: names, AlbumTagged: 3, AlbumKinds: 1}, durs).OK, "exactly half carry the tag")

	v := judge(t, Folder{Names: names, AlbumTagged: 2, AlbumKinds: 1}, durs)
	require.False(t, v.OK)
	require.Contains(t, v.Why, "under half")

	v = judge(t, Folder{Names: names, AlbumTagged: 6, AlbumKinds: 2}, durs)
	require.False(t, v.OK)
	require.Contains(t, v.Why, "separate books")

	v = judge(t, Folder{Names: names, Playlist: true}, durs)
	require.False(t, v.OK)
	require.Contains(t, v.Why, "playlist")
}

func TestFolderChapterBook_durations(t *testing.T) {
	names := bat(1, 5)

	// An hour exactly is chapter-sized; a second more is a book.
	require.True(t, judge(t, Folder{Names: names}, []int{3600, 3600, 3600, 3600, 3600}).OK)
	v := judge(t, Folder{Names: names}, []int{3601, 3601, 3601, 3601, 3601})
	require.False(t, v.OK)
	require.Contains(t, v.Why, "whole books")

	// The median decides, not one long member.
	require.True(t, judge(t, Folder{Names: names}, []int{600, 600, 600, 20000, 600}).OK)
	require.False(t, judge(t, Folder{Names: names}, []int{600, 7200, 7200, 7200, 600}).OK)

	// An even count averages the middle two.
	n4 := bat(1, 4)
	v = judge(t, Folder{Names: n4}, []int{1000, 2000, 3000, 4000})
	require.True(t, v.OK, v.Why)
	require.Equal(t, 2500, v.MedianSec)

	// Unreadable durations do not vote; all unreadable refuses the folder.
	v = judge(t, Folder{Names: names}, []int{0, 0, 0, 0, 0})
	require.False(t, v.OK)
	require.Contains(t, v.Why, "readable")
	v = judge(t, Folder{Names: names}, []int{0, 0, 600, 0, 0})
	require.True(t, v.OK, v.Why)
	require.Equal(t, 600, v.MedianSec)
}

func TestFolderChapterBook_durationsAreLazy(t *testing.T) {
	calls := 0
	read := func() ([]int, error) { calls++; return shortDurs(5), nil }

	// A folder that fails the numbering test never reads a duration.
	bad := append(bat(1, 3), "05 - Joker.mp3", "06 - Penguin.mp3")
	_, err := FolderChapterBook(Folder{Names: bad}, read)
	require.NoError(t, err)
	require.Zero(t, calls, "durations were read for a folder whose numbering failed")

	v, err := FolderChapterBook(Folder{Names: bat(1, 5)}, read)
	require.NoError(t, err)
	require.True(t, v.OK)
	require.Equal(t, 1, calls)
}

func TestFolderChapterBook_durationErrorRefuses(t *testing.T) {
	boom := errors.New("canceled")
	v, err := FolderChapterBook(Folder{Names: bat(1, 5)}, func() ([]int, error) { return nil, boom })
	require.ErrorIs(t, err, boom)
	require.False(t, v.OK)

	v, err = FolderChapterBook(Folder{Names: bat(1, 5)}, known(shortDurs(4)))
	require.Error(t, err, "a duration count that does not match the files is a caller bug, not a verdict")
	require.False(t, v.OK)
}

// Each guard, switched off, lets through exactly the shape it exists to refuse:
// the mutant check the scanner's corpus runs, here against the rule directly.
func TestFolderChapterBook_guardsEachRefuseTheirShape(t *testing.T) {
	gap := []string{"01 - Joker.mp3", "02 - Riddler.mp3", "04 - Penguin.mp3", "05 - Bane.mp3"}
	longFiles := []int{7200, 7200, 7200, 7200}
	names := bat(1, 6)

	cases := []struct {
		name  string
		f     Folder
		durs  []int
		guard Guard
	}{
		{"contiguity", Folder{Names: gap}, shortDurs(4), GuardContiguity},
		{"median", Folder{Names: bat(1, 4)}, longFiles, GuardMedian},
		{"album coverage", Folder{Names: names, AlbumTagged: 1, AlbumKinds: 1}, shortDurs(6), GuardAlbumCoverage},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			require.False(t, judge(t, c.f, c.durs).OK, "the guard is on and must refuse this shape")
			c.f.Off = c.guard
			require.True(t, judge(t, c.f, c.durs).OK, "with the guard off the shape must pass: this row depends on it")
		})
	}

	// A guard that is off does not relax another one.
	f := Folder{Names: gap, Off: GuardMedian}
	require.False(t, judge(t, f, shortDurs(4)).OK)
}

func TestContiguousFromStart(t *testing.T) {
	require.True(t, ContiguousFromStart([]int{1, 2, 3}))
	require.True(t, ContiguousFromStart([]int{3, 1, 2}), "order does not matter")
	require.True(t, ContiguousFromStart([]int{0, 1, 2}))
	require.True(t, ContiguousFromStart([]int{1}))
	require.False(t, ContiguousFromStart(nil))
	require.False(t, ContiguousFromStart([]int{2, 3, 4}))
	require.False(t, ContiguousFromStart([]int{1, 2, 2, 3}), "duplicates are not a run")
	require.False(t, ContiguousFromStart([]int{1, 3}))
	require.False(t, ContiguousFromStart([]int{1997, 1998}))
}
