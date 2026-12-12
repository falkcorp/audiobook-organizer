// file: internal/scanner/chapter_probe_failures.go
// guid: ef2e509e-770d-4149-9524-94f1196a8a2f

package scanner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strings"
	"sync"

	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// Chapter-extraction failures used to be logged one Warn per book. On a
// library-sized scan that is tens of thousands of lines, and on prod
// (2026-12-12) the flood kept journald busy enough to be a visible share of
// U0's CPU. They are now aggregated per run (chapterProbeFailures, carried on
// scanRunCounters) and reported as:
//
//   - one Warn the FIRST time each (stage, reason) pair is seen in a run, so a
//     new failure mode is visible immediately and not only at the end;
//   - a Debug line per failure (off at the default level);
//   - an Info rollup every chapterFailureRollupEvery failures, so a scan that
//     runs for hours still shows progress on the problem;
//   - one Warn summary at the end of the run: counts by reason and a few
//     sample paths for each.
//
// Outside a scan run (no run counters on ctx) a failure is still logged per
// call, as before: there is no run summary to fold it into.

const (
	chapterFailureSamples     = 3
	chapterFailureRollupEvery = 1000
	chapterFailureDetailMax   = 240
)

// Stages of chapter extraction that can fail.
const (
	chapterStageEmbedded  = "embedded-chapter probe"
	chapterStageDuration  = "track-duration probe"
	chapterStageStoreRead = "store read"
	chapterStageStoreSave = "store write"
)

type chapterFailureBucket struct {
	count   int64
	samples []string
}

// chapterProbeFailures is one run's tally of chapter-extraction failures.
// The zero value is ready to use; it is safe for concurrent use by the
// run's workers.
type chapterProbeFailures struct {
	mu      sync.Mutex
	total   int64
	buckets map[string]*chapterFailureBucket
}

// record counts one failure and logs what the policy above calls for.
func (f *chapterProbeFailures) record(log logger.Logger, stage, path string, err error) {
	key := stage + ": " + classifyChapterFailure(path, err)
	detail := chapterFailureDetail(path, err)

	f.mu.Lock()
	if f.buckets == nil {
		f.buckets = make(map[string]*chapterFailureBucket)
	}
	b := f.buckets[key]
	first := b == nil
	if first {
		b = &chapterFailureBucket{}
		f.buckets[key] = b
	}
	b.count++
	if len(b.samples) < chapterFailureSamples {
		b.samples = append(b.samples, detail)
	}
	f.total++
	total := f.total
	f.mu.Unlock()

	if first {
		log.Warn("chapter extraction: first %q failure this scan (further ones are counted and summarized at the end): %s",
			key, logger.SanitizeLogValue(detail))
	} else {
		log.Debug("chapter extraction failed (%s): %s", key, logger.SanitizeLogValue(detail))
	}
	if total%chapterFailureRollupEvery == 0 {
		log.Info("chapter extraction: %d failures so far this scan (%s)", total, f.countsLine())
	}
}

// countsLine renders "reason=N, reason=N" in descending count order.
func (f *chapterProbeFailures) countsLine() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	keys := f.sortedKeysLocked()
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("%s=%d", k, f.buckets[k].count)
	}
	return strings.Join(parts, ", ")
}

func (f *chapterProbeFailures) sortedKeysLocked() []string {
	keys := make([]string, 0, len(f.buckets))
	for k := range f.buckets {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		ci, cj := f.buckets[keys[i]].count, f.buckets[keys[j]].count
		if ci != cj {
			return ci > cj
		}
		return keys[i] < keys[j]
	})
	return keys
}

// reportSummary logs the end-of-run summary: one line with the total and
// one line per reason with its samples. Silent when nothing failed.
func (f *chapterProbeFailures) reportSummary(log logger.Logger) {
	f.mu.Lock()
	total := f.total
	keys := f.sortedKeysLocked()
	type row struct {
		key     string
		count   int64
		samples []string
	}
	rows := make([]row, len(keys))
	for i, k := range keys {
		rows[i] = row{k, f.buckets[k].count, append([]string(nil), f.buckets[k].samples...)}
	}
	f.mu.Unlock()

	if total == 0 {
		return
	}
	log.Warn("scan summary: %d chapter-extraction failures across %d reason(s); those books keep no chapters until a later scan succeeds",
		total, len(rows))
	for _, r := range rows {
		log.Warn("scan summary: chapter extraction %s: %d (e.g. %s)",
			r.key, r.count, logger.SanitizeLogValue(strings.Join(r.samples, " | ")))
	}
}

// classifyChapterFailure buckets an error into a short, stable reason. The
// path is cut out of the message before matching text, so a book whose name
// happens to contain a matched phrase cannot pick its own bucket.
func classifyChapterFailure(path string, err error) string {
	if err == nil {
		return "unknown"
	}
	msg := err.Error()
	if path != "" {
		msg = strings.ReplaceAll(msg, path, "")
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, exec.ErrNotFound):
		return "probe tool not installed"
	case errors.Is(err, os.ErrNotExist), strings.Contains(msg, "No such file or directory"):
		return "file missing"
	case strings.Contains(msg, "Invalid data found when processing input"),
		strings.Contains(msg, "moov atom not found"):
		return "unreadable or corrupt file"
	case strings.Contains(msg, "chapters parse"), strings.Contains(msg, "start_time"), strings.Contains(msg, "end_time"):
		return "unparseable probe output"
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return "probe exited non-zero"
	}
	return "other error"
}

// chapterFailureDetail is one sample: the first line of the error, prefixed
// with the path unless it already names it, capped so a multi-line ffprobe stderr cannot bloat the summary.
func chapterFailureDetail(path string, err error) string {
	msg := "<nil>"
	if err != nil {
		msg = err.Error()
	}
	msg = strings.TrimSpace(msg)
	if i := strings.IndexByte(msg, '\n'); i >= 0 {
		msg = msg[:i]
	}
	if len(msg) > chapterFailureDetailMax {
		msg = msg[:chapterFailureDetailMax] + "..."
	}
	if path != "" && strings.Contains(msg, path) {
		return msg // the probe errors already name the file
	}
	return path + ": " + msg
}

// chapterFailuresFrom returns the run's aggregator, or nil outside a run.
func chapterFailuresFrom(ctx context.Context) *chapterProbeFailures {
	if ctx == nil {
		return nil
	}
	if c, ok := ctx.Value(scanRunCountersKey{}).(*scanRunCounters); ok && c != nil {
		return &c.chapterFailures
	}
	return nil
}

// recordChapterFailure is the single entry point PersistChaptersForBook and
// its helpers use for a failure. scanLog is nil-safe.
func recordChapterFailure(ctx context.Context, scanLog logger.Logger, stage, path string, err error) {
	if scanLog == nil {
		scanLog = defaultLog
	}
	if f := chapterFailuresFrom(ctx); f != nil {
		f.record(scanLog, stage, path, err)
		return
	}
	scanLog.Warn("chapter extraction %s failed for %s: %v", stage,
		logger.SanitizeLogValue(path), logger.SanitizeLogErr(err))
}

// chapterProbeSlots caps how many chapter/duration probe subprocesses
// (ffprobe, mediainfo) the scan runs at once across ALL its workers.
//
// Without it the cap was the scan's worker count, which defaults to
// max(NumCPU, 4): on prod every core ran a probe subprocess at the same time
// as the workers' own tag parsing and hashing, and U0 sat at 10+ cores with
// its fans up (2026-12-12). Half the cores keeps the probes moving while
// leaving the rest for the workers' in-process work and the server itself.
// Package-level, not per run: two concurrent scans (library.scan and a
// folder auto-scan) share it, which is the point.
var chapterProbeSlots = make(chan struct{}, chapterProbeLimit(runtime.NumCPU()))

func chapterProbeLimit(cpus int) int {
	return max(1, cpus/2)
}

// acquireChapterProbeSlot blocks until a probe slot is free or ctx ends.
// The probe's own timeout starts AFTER this returns, so time spent queued
// here never counts against chapterProbeTimeout.
func acquireChapterProbeSlot(ctx context.Context) (release func(), err error) {
	select {
	case chapterProbeSlots <- struct{}{}:
		return func() { <-chapterProbeSlots }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
