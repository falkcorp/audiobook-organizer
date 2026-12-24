// file: internal/server/handlers/review/summary_test.go
// guid: ff21f352-85ef-4859-b4a7-b7bb0e6f1dd5

package reviewhandler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/audience"
)

func getSummary(t *testing.T, h *SummaryHandler, a audience.Audience, query string) Summary {
	t.Helper()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	req := httptest.NewRequest(http.MethodGet, "/review/summary"+query, nil)
	c.Request = req.WithContext(audience.WithResolver(req.Context(), func() audience.Audience { return a }))
	h.GetSummary(c)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var body struct {
		Data Summary `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	return body.Data
}

func fixed(id string, sec SectionCount, calls *atomic.Int32) Source {
	return Source{ID: id, Count: func(context.Context) SectionCount { calls.Add(1); return sec }}
}

func TestSummary_AddsUpAndCaches(t *testing.T) {
	var calls atomic.Int32
	h := NewSummary(
		fixed("metadata", Counted(7), &calls),
		fixed("dupes", Disabled("dupes_section_off", "off"), &calls),
		fixed("regroup", Counted(2), &calls),
	)
	got := getSummary(t, h, audience.Everything, "")
	require.Equal(t, 9, got.TotalActionable)
	require.Equal(t, []string{"metadata", "dupes", "regroup"}, []string{got.Sections[0].ID, got.Sections[1].ID, got.Sections[2].ID})
	require.Equal(t, "dupes_section_off", got.Sections[1].Reason.Code)
	getSummary(t, h, audience.Everything, "")
	require.EqualValues(t, 3, calls.Load(), "the second read is served from the cache")
	getSummary(t, h, audience.Everything, "?refresh=true")
	require.EqualValues(t, 6, calls.Load())
}

// A count that has answered is over: a refresh right behind it counts again. It
// used to find the last count still marked as running now and then, and said the
// section took too long.
func TestSummary_ARefreshRightAfterACountIsNotRefused(t *testing.T) {
	var calls atomic.Int32
	h := NewSummary(fixed("metadata", Counted(7), &calls))
	const rounds = 20000
	for range rounds {
		require.Equal(t, 7, h.summary(t.Context(), true).TotalActionable)
	}
	require.EqualValues(t, rounds, calls.Load())
}

// A source that panics or never answers costs its own section, not the page.
func TestSummary_OneBadSourceIsUnavailable(t *testing.T) {
	var calls atomic.Int32
	hang := make(chan struct{})
	t.Cleanup(func() { close(hang) })
	h := NewSummary(
		fixed("metadata", Counted(7), &calls),
		Source{ID: "authors", Count: func(context.Context) SectionCount { panic("boom") }},
		Source{ID: "repairs", Count: func(context.Context) SectionCount { calls.Add(1); <-hang; return Counted(1) }},
	)
	h.timeout = 30 * time.Millisecond
	got := getSummary(t, h, audience.Everything, "")
	require.Equal(t, 7, got.TotalActionable)
	require.Equal(t, SectionUnavailable, got.Sections[1].State)
	require.Equal(t, SectionUnavailable, got.Sections[2].State)
	require.Equal(t, "timeout", got.Sections[2].Reason.Code)

	getSummary(t, h, audience.Everything, "")
	require.EqualValues(t, 3, calls.Load(), "metadata is counted again, the hung source is not started twice")
}

// The repairs count reads each trial's rows once and remembers the answer. Cut off
// at the caller's deadline after a restart, it would never get to remember it.
func TestSummary_AWarmingCountFinishesAfterTheCallerGaveUp(t *testing.T) {
	var warm atomic.Bool
	release := make(chan struct{})
	h := NewSummary(Source{ID: "repairs", Warms: true, Count: func(ctx context.Context) SectionCount {
		if !warm.Load() {
			select {
			case <-release:
				warm.Store(true)
			case <-ctx.Done():
				return Unavailable("error", "cut off")
			}
		}
		return Counted(3)
	}})
	h.timeout = 30 * time.Millisecond
	require.Equal(t, "timeout", getSummary(t, h, audience.Everything, "").Sections[0].Reason.Code)
	close(release)
	require.Eventually(t, func() bool {
		return getSummary(t, h, audience.Everything, "").TotalActionable == 3
	}, 5*time.Second, 5*time.Millisecond)
}

// The counts include hidden books, so nobody but the owner is given one.
func TestSummary_OthersGetNoCounts(t *testing.T) {
	var calls atomic.Int32
	h := NewSummary(fixed("metadata", Counted(7), &calls))
	getSummary(t, h, audience.Everything, "")
	for _, a := range []audience.Audience{audience.Clean, audience.Explicit} {
		got := getSummary(t, h, a, "")
		require.Zero(t, got.TotalActionable)
		require.Equal(t, SectionDisabled, got.Sections[0].State)
		require.Zero(t, got.Sections[0].Actionable)
		require.Equal(t, "owner_only", got.Sections[0].Reason.Code)
	}
	require.EqualValues(t, 1, calls.Load())
}
