// file: internal/scanner/chapter_probe_failures_test.go
// guid: aa26cf42-7874-4422-9371-97f174389f82

package scanner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// levelCountLogger counts lines per level and keeps the Warn texts.
type levelCountLogger struct {
	logger.Logger
	mu                  sync.Mutex
	debug, info, warn   int
	warnLines, infoLine []string
}

func newLevelCountLogger() *levelCountLogger {
	return &levelCountLogger{Logger: logger.New("test")}
}

func (l *levelCountLogger) Debug(string, ...any) {
	l.mu.Lock()
	l.debug++
	l.mu.Unlock()
}

func (l *levelCountLogger) Info(format string, args ...any) {
	l.mu.Lock()
	l.info++
	l.infoLine = append(l.infoLine, fmt.Sprintf(format, args...))
	l.mu.Unlock()
}

func (l *levelCountLogger) Warn(format string, args ...any) {
	l.mu.Lock()
	l.warn++
	l.warnLines = append(l.warnLines, fmt.Sprintf(format, args...))
	l.mu.Unlock()
}

// TestChapterFailures_BatchedNotPerBook is the regression for the journald
// flood: 2,500 failures of one kind must produce one first-seen Warn, two
// Info rollups and a two-line summary, not 2,500 Warns.
func TestChapterFailures_BatchedNotPerBook(t *testing.T) {
	ctx, counts := withScanRunCounters(context.Background())
	log := newLevelCountLogger()

	var wg sync.WaitGroup
	for w := 0; w < 10; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 250; i++ {
				p := fmt.Sprintf("/lib/book-%d-%d.m4b", w, i)
				recordChapterFailure(ctx, log, chapterStageEmbedded, p,
					fmt.Errorf("ffprobe chapters %s: %w", p, context.DeadlineExceeded))
			}
		}(w)
	}
	wg.Wait()

	require.Equal(t, 1, log.warn, "only the first failure of a kind is a Warn")
	require.Equal(t, 2499, log.debug)
	require.Equal(t, 2, log.info, "one rollup per %d failures", chapterFailureRollupEvery)

	counts.chapterFailures.reportSummary(log)
	require.Equal(t, 3, log.warn, "summary adds a total line and one line per reason")
	summary := log.warnLines[2]
	require.Contains(t, summary, "embedded-chapter probe: timeout: 2500")
	require.Equal(t, chapterFailureSamples, strings.Count(summary, "/lib/book-"), "samples are capped")
}

func TestChapterFailures_EachNewReasonWarnsOnce(t *testing.T) {
	ctx, counts := withScanRunCounters(context.Background())
	log := newLevelCountLogger()

	for i := 0; i < 3; i++ {
		recordChapterFailure(ctx, log, chapterStageEmbedded, "/a", os.ErrNotExist)
		recordChapterFailure(ctx, log, chapterStageDuration, "/b", context.DeadlineExceeded)
		recordChapterFailure(ctx, log, chapterStageStoreSave, "/c", errors.New("pebble closed"))
	}
	require.Equal(t, 3, log.warn)
	require.Equal(t, 6, log.debug)

	counts.chapterFailures.reportSummary(log)
	require.Equal(t, 3+1+3, log.warn)
}

func TestChapterFailures_SilentSummaryWhenNothingFailed(t *testing.T) {
	_, counts := withScanRunCounters(context.Background())
	log := newLevelCountLogger()
	counts.chapterFailures.reportSummary(log)
	require.Zero(t, log.warn)
}

// Outside a scan run there is no summary to fold into, so each failure is
// still logged on its own.
func TestChapterFailures_OutsideRunLogsPerCall(t *testing.T) {
	log := newLevelCountLogger()
	for i := 0; i < 3; i++ {
		recordChapterFailure(context.Background(), log, chapterStageEmbedded, "/x", errors.New("boom"))
	}
	require.Equal(t, 3, log.warn)
}

func TestClassifyChapterFailure(t *testing.T) {
	exitErr := &exec.ExitError{}
	cases := []struct {
		name string
		path string
		err  error
		want string
	}{
		{"timeout", "/a", fmt.Errorf("ffprobe /a: %w: signal: killed", context.DeadlineExceeded), "timeout"},
		{"canceled", "/a", context.Canceled, "canceled"},
		{"no binary", "/a", exec.ErrNotFound, "probe tool not installed"},
		{"missing", "/a", os.ErrNotExist, "file missing"},
		{"missing stderr", "/a", errors.New("ffprobe chapters /a: exit status 1: /a: No such file or directory"), "file missing"},
		{"corrupt", "/a", errors.New("ffprobe chapters /a: exit status 1: /a: Invalid data found when processing input"), "unreadable or corrupt file"},
		{"parse", "/a", errors.New("ffprobe chapters parse /a: unexpected end of JSON input"), "unparseable probe output"},
		{"exit", "/a", fmt.Errorf("ffprobe chapters /a: %w", exitErr), "probe exited non-zero"},
		{"other", "/a", errors.New("pebble closed"), "other error"},
		// A path that contains a matched phrase must not pick the bucket.
		{"path text ignored", "/lib/No such file or directory/x.m4b",
			errors.New("pebble closed at /lib/No such file or directory/x.m4b"), "other error"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			require.Equal(t, c.want, classifyChapterFailure(c.path, c.err))
		})
	}
}

func TestChapterFailureDetail_FirstLineCapped(t *testing.T) {
	d := chapterFailureDetail("/p", errors.New("line one\nline two"))
	require.Equal(t, "/p: line one", d)
	long := chapterFailureDetail("/p", errors.New(strings.Repeat("x", 1000)))
	require.LessOrEqual(t, len(long), len("/p: ")+chapterFailureDetailMax+3)
}

func TestChapterProbeLimit(t *testing.T) {
	require.Equal(t, 1, chapterProbeLimit(1))
	require.Equal(t, 1, chapterProbeLimit(2))
	require.Equal(t, 6, chapterProbeLimit(12))
	require.Equal(t, 16, chapterProbeLimit(32))
}

func TestAcquireChapterProbeSlot_HonoursCancel(t *testing.T) {
	// Fill every slot, then a canceled ctx must return rather than block.
	var releases []func()
	for i := 0; i < cap(chapterProbeSlots); i++ {
		r, err := acquireChapterProbeSlot(context.Background())
		require.NoError(t, err)
		releases = append(releases, r)
	}
	defer func() {
		for _, r := range releases {
			r()
		}
	}()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := acquireChapterProbeSlot(ctx)
	require.ErrorIs(t, err, context.Canceled)
}
