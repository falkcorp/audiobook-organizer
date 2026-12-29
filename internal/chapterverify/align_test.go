// file: internal/chapterverify/align_test.go
// guid: aa7aadf3-6437-45bf-a32e-8d6dc982c4cb

package chapterverify

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

// gothamList is a 3007 s recording: a 2 s jingle, 3000 s of book, a 5 s jingle.
func gothamList() Listed {
	return Listed{RuntimeSec: 3007, IntroSec: 2, OutroSec: 5, Chapters: []Chapter{
		{0, "Opening Credits"}, {102, "Chapter 1"}, {1502, " Chapter 2 "},
	}}
}

func TestAlignListed_TakesTheFitThatIsClosest(t *testing.T) {
	for _, c := range []struct {
		name string
		file float64
		want Alignment
		at   float64 // where chapter 1 starts in the file
	}{
		{"both jingles kept", 3007, AlignAsGiven, 102},
		// 2 s is within the tolerance of the full recording: the first fit within
		// tolerance would leave every chapter 2 s late.
		{"opening jingle cut", 3005, AlignNoIntro, 100},
		{"closing jingle cut", 3002, AlignNoOutro, 102},
		{"both cut", 3000, AlignNoIntroOutro, 100},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := AlignListed(gothamList(), c.file, 5)
			require.NoError(t, err)
			require.Equal(t, c.want, got.Alignment)
			require.InDelta(t, 0, got.DiffSec, 1e-9)
			require.Equal(t, []Chapter{{0, "Opening Credits"}, {c.at, "Chapter 1"}, {c.at + 1400, "Chapter 2"}}, got.Chapters)
		})
	}
}

func TestAlignListed_Refuses(t *testing.T) {
	edit := func(f func(*Listed)) Listed { l := gothamList(); f(&l); return l }
	for _, c := range []struct {
		name, reason string
		l            Listed
		file         float64
	}{
		{"another edition", RefuseRuntime, gothamList(), 2400},
		{"just over the tolerance", RefuseRuntime, gothamList(), 3013},
		{"no length", RefuseList, edit(func(l *Listed) { l.RuntimeSec = 0 }), 3007},
		{"one chapter", RefuseList, edit(func(l *Listed) { l.Chapters = l.Chapters[:1] }), 3007},
		{"a chapter with no title", RefuseList, edit(func(l *Listed) { l.Chapters[1].Title = "  " }), 3007},
		{"chapters out of order", RefuseList, edit(func(l *Listed) { l.Chapters[2].StartSec = 90 }), 3007},
		{"two chapters at one time", RefuseList, edit(func(l *Listed) { l.Chapters[2].StartSec = 102.5 }), 3007},
		{"a chapter past the end", RefuseList, edit(func(l *Listed) { l.Chapters[2].StartSec = 3007 }), 3007},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := AlignListed(c.l, c.file, 5)
			var refused *AlignError
			require.True(t, errors.As(err, &refused), "err = %v", err)
			require.Equal(t, c.reason, refused.Reason)
			require.Nil(t, got.Chapters)
		})
	}
	_, err := AlignListed(gothamList(), 0, 5)
	require.Error(t, err)
}
