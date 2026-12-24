// file: internal/server/handlers/review/summary.go
// guid: 1244cef7-954e-4f7d-bb78-8f73a3477e19

package reviewhandler

import (
	"context"
	"fmt"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/falkcorp/audiobook-organizer/internal/audience"
	"github.com/falkcorp/audiobook-organizer/internal/httputil"
)

// GET /review/summary: how many things need the owner, per section of the
// unified review queue. Nothing is stored for it: each section counts the
// source that already owns its items, so there is no second copy to drift.
//
// The counts cover the whole library, hidden books included, so only a caller
// who sees every book gets them; anyone else is told every section is off.

// Section states.
const (
	SectionOK          = "ok"
	SectionDisabled    = "disabled"    // off by a setting, or not for this caller
	SectionUnavailable = "unavailable" // the source could not answer now
)

// SectionReason says why a section has no count.
type SectionReason struct {
	Code string `json:"code"`
	Text string `json:"text"`
}

// SectionCount is one section of the summary.
type SectionCount struct {
	ID         string         `json:"id"`
	State      string         `json:"state"`
	Actionable int            `json:"actionable"`
	Reason     *SectionReason `json:"reason,omitempty"`
}

// Source counts one section. Count reads the source of truth and must honour
// ctx where it can; ID is stable, it is the section's name in URLs.
type Source struct {
	ID    string
	Count func(ctx context.Context) SectionCount

	// Warms marks a count that fills a cache the next one is served from. It may
	// go on after the caller gave up, for up to summaryWarmTimeout: stopped at
	// the caller's deadline, a slow first count would start over on every poll.
	Warms bool
}

// Counted, Disabled and Unavailable build a source's answer.
func Counted(n int) SectionCount { return SectionCount{State: SectionOK, Actionable: n} }

func Disabled(code, text string) SectionCount {
	return SectionCount{State: SectionDisabled, Reason: &SectionReason{Code: code, Text: text}}
}

func Unavailable(code, text string) SectionCount {
	return SectionCount{State: SectionUnavailable, Reason: &SectionReason{Code: code, Text: text}}
}

const (
	summarySourceTimeout = 5 * time.Second
	summaryMaxAge        = 60 * time.Second
	summaryWarmTimeout   = 2 * time.Minute
	summarySlowSection   = time.Second
)

// Summary is the body of GET /review/summary.
type Summary struct {
	Sections        []SectionCount `json:"sections"`
	TotalActionable int            `json:"total_actionable"`
	GeneratedAt     time.Time      `json:"generated_at"`
}

// SummaryHandler serves GET /review/summary.
type SummaryHandler struct {
	sources []*summarySource
	timeout time.Duration
	maxAge  time.Duration

	// mu is held while counting, so callers that miss together share one count.
	mu     sync.Mutex
	cached *Summary
}

type summarySource struct {
	Source
	// running is set while a count is in flight, including one that outlived
	// its timeout: a stuck source gets one goroutine, not one per poll.
	running atomic.Bool
}

// NewSummary builds the handler over sources, in section order.
func NewSummary(sources ...Source) *SummaryHandler {
	h := &SummaryHandler{timeout: summarySourceTimeout, maxAge: summaryMaxAge}
	for _, s := range sources {
		h.sources = append(h.sources, &summarySource{Source: s})
	}
	return h
}

// GetSummary handles GET /api/v1/review/summary. ?refresh=true counts again
// instead of serving a count up to a minute old. One failing source marks its
// own section unavailable; the answer is still 200.
func (h *SummaryHandler) GetSummary(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	ctx := c.Request.Context()
	if audience.FromContext(ctx) != audience.Everything {
		out := Summary{Sections: make([]SectionCount, 0, len(h.sources)), GeneratedAt: time.Now().UTC()}
		for _, s := range h.sources {
			sec := Disabled("owner_only", "Only the library owner's queue is counted here.")
			sec.ID = s.ID
			out.Sections = append(out.Sections, sec)
		}
		httputil.RespondWithOK(c, out)
		return
	}
	httputil.RespondWithOK(c, h.summary(ctx, c.Query("refresh") == "true"))
}

func (h *SummaryHandler) summary(ctx context.Context, refresh bool) Summary {
	asked := time.Now()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cached != nil {
		age := time.Since(h.cached.GeneratedAt)
		// A refresh that waited behind another count takes that one's answer.
		if (!refresh && age < h.maxAge) || h.cached.GeneratedAt.After(asked) {
			return *h.cached
		}
	}
	// The count outlives a caller who leaves: the next one is served from it.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), h.timeout)
	defer cancel()
	out := Summary{Sections: make([]SectionCount, len(h.sources))}
	var wg sync.WaitGroup
	for i, s := range h.sources {
		wg.Go(func() { out.Sections[i] = s.count(ctx) })
	}
	wg.Wait()
	settled := true
	for _, sec := range out.Sections {
		if sec.State == SectionOK {
			out.TotalActionable += sec.Actionable
		}
		settled = settled && sec.State != SectionUnavailable
	}
	out.GeneratedAt = time.Now().UTC()
	h.cached = &out
	if !settled {
		// Do not hold on to "try again shortly" for a minute.
		h.cached = nil
	}
	return out
}

// count runs the source, giving up at ctx's deadline even when the source does
// not look at ctx.
func (s *summarySource) count(ctx context.Context) SectionCount {
	busy := Unavailable("timeout", "This took too long to count.")
	busy.ID = s.ID
	if !s.running.CompareAndSwap(false, true) {
		return busy
	}
	done := make(chan SectionCount, 1)
	go func() {
		sec := s.run(ctx)
		// Free before the answer is handed over: a caller who counts again right
		// away must not find this count still marked as running.
		s.running.Store(false)
		done <- sec
	}()
	select {
	case sec := <-done:
		sec.ID = s.ID
		return sec
	case <-ctx.Done():
		reviewLog.Warn("review summary: section %s did not answer in time", s.ID)
		return busy
	}
}

// run counts the source once. A panic is answered as an unavailable section.
func (s *summarySource) run(ctx context.Context) (sec SectionCount) {
	defer func() {
		if r := recover(); r != nil {
			reviewLog.Error("review summary: section %s panicked: %v\n%s", s.ID, r, debug.Stack())
			sec = Unavailable("error", "This could not be counted.")
		}
	}()
	if s.Warms {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), summaryWarmTimeout)
		defer cancel()
	}
	start := time.Now()
	sec = s.Count(ctx)
	if took := time.Since(start); took >= summarySlowSection {
		reviewLog.Info("review summary: section %s took %d ms", s.ID, took.Milliseconds())
	}
	return sec
}

// Failed is Unavailable for an unexpected error, which is logged and not shown.
func Failed(section string, err error) SectionCount {
	reviewLog.Warn("review summary: section %s: %v", section, err)
	return Unavailable("error", fmt.Sprintf("The %s section could not be counted.", section))
}
