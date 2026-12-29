// file: internal/metadata/audnexus_chapters_test.go
// guid: 5cd3259e-d761-4430-b591-d9325961809c

package metadata

import (
	"context"
	"io"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

// noChapters is Audnexus' own answer for a book it has no list for.
func noChapters(w http.ResponseWriter) {
	w.WriteHeader(http.StatusNotFound)
	_, _ = io.WriteString(w, `{"error":{"code":"NOT_FOUND","message":"Item not available"}}`)
}

const gothamChapters = `{"asin":"B0GOTHAM99","brandIntroDurationMs":2043,"brandOutroDurationMs":5061,"isAccurate":true,"region":"uk",
"runtimeLengthMs":3007104,"runtimeLengthSec":3007,"chapters":[
{"lengthMs":100000,"startOffsetMs":0,"startOffsetSec":0,"title":"Opening Credits"},
{"lengthMs":2907104,"startOffsetMs":100000,"startOffsetSec":100,"title":" Chapter 1 "}]}`

// The list comes from the first store that has one, in seconds.
func TestAudnexusChapters_WalksTheStoresAndReadsTheList(t *testing.T) {
	c, rl, done := plainAudnexus(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("region") != "uk" {
			noChapters(w)
			return
		}
		_, _ = io.WriteString(w, gothamChapters)
	})
	defer done()
	got, err := c.ChaptersByASIN(context.Background(), "b0gotham99")
	require.NoError(t, err)
	require.Equal(t, &ChapterList{
		ASIN: "B0GOTHAM99", Region: "uk", Accurate: true, RuntimeSec: 3007.104, IntroSec: 2.043, OutroSec: 5.061,
		Chapters: []ListedChapter{{0, "Opening Credits"}, {100, "Chapter 1"}},
	}, got)
	require.Equal(t, []string{"/books/B0GOTHAM99/chapters?region=us", "/books/B0GOTHAM99/chapters?region=uk"}, rl.seen)
}

func TestAudnexusChapters_NoStoreHasAList(t *testing.T) {
	c, rl, done := plainAudnexus(func(w http.ResponseWriter, _ *http.Request) { noChapters(w) })
	defer done()
	_, err := c.ChaptersByASIN(context.Background(), "B0GOTHAM99")
	require.True(t, IsNotFound(err), "err = %v", err)
	require.Equal(t, len(audnexusChapterRegions), rl.n())

	_, err = c.ChaptersByASIN(context.Background(), "Batmobiles")
	require.True(t, IsBadASIN(err), "err = %v", err)
	require.Equal(t, len(audnexusChapterRegions), rl.n(), "a word is not sent")
}

// A store that failed may be the one that has the list, so the answer is a
// failure to be asked again, not a not-found.
func TestAudnexusChapters_AFailedStoreIsNotANotFound(t *testing.T) {
	c, _, done := plainAudnexus(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("region") == "us" {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		noChapters(w)
	})
	defer done()
	_, err := c.ChaptersByASIN(context.Background(), "B0GOTHAM99")
	require.Error(t, err)
	require.False(t, IsNotFound(err))
}
