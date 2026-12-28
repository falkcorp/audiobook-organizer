// file: internal/plugins/maintenance/file_intro_yieldwait_test.go
// guid: 5d0a7c4e-8b1f-4e63-9a52-3f6c1d2b7e90

package maintenance

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/transcribe"
	"github.com/falkcorp/mediacore/tasks"
)

// Review N1: the waits of the native transcribe-file-intros run (the outage
// retry sleep) stop at the yield margin, and the whisper call itself ends at the call
// margin (N16, file_intro_round4_test.go), so a wait does not carry a native run
// to its timeout, which is terminal. The two exceptions are documented on
// fileIntroBatchLoop.run: nothing is bounded until this attempt's batch 0 is
// done, and a scan that outlasts a whole attempt found by a resumed attempt.
// HEAD passes no giveUp and waits as it always did.

// fileIntroOutageErr is the recognized network failure of a dead pool.
func fileIntroOutageErr() error {
	return &transcribe.TransportError{Endpoints: []string{"http://192.0.2.10:8000"}, Err: errors.New("connection refused"), Recognized: true}
}

func TestFileIntroYieldWait_OutageRetrySleepGivesUpInsideTheMargin(t *testing.T) {
	origFn, origOutage, origPause := fileIntroWhisperFn, fileIntroOutageInterval, fileIntroPauseInterval
	t.Cleanup(func() {
		fileIntroWhisperFn, fileIntroOutageInterval, fileIntroPauseInterval = origFn, origOutage, origPause
	})
	fileIntroOutageInterval = time.Hour // only giveUp can end the sleep
	fileIntroPauseInterval = 2 * time.Millisecond

	for _, tc := range []struct {
		name   string
		giveUp func(start time.Time) bool
	}{
		{"inside the margin before the sleep", func(time.Time) bool { return true }},
		{"the margin arrives during the sleep", func(start time.Time) bool { return time.Since(start) > 30*time.Millisecond }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			fileIntroWhisperFn = func(context.Context, map[string]fileIntroJob, func(int, int)) (map[string]fileIntroWhisperResult, error) {
				calls.Add(1)
				return nil, fileIntroOutageErr()
			}
			w := (&fileIntroWorker{reporter: &lastProgressReporter{}})
			start := time.Now()
			w.giveUp = func() bool { return tc.giveUp(start) }
			type ret struct {
				out map[string]fileIntroWhisperResult
				err error
			}
			done := make(chan ret, 1)
			go func() {
				out, err := w.callWhisper(context.Background(), map[string]fileIntroJob{"f1": {Path: "/lib/a.m4b"}})
				done <- ret{out, err}
			}()
			select {
			case r := <-done:
				if !errors.Is(r.err, errFileIntroYieldNow) {
					t.Fatalf("err = %v, want errFileIntroYieldNow (not the outage error, not a timeout)", r.err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the outage retry sleep did not give up inside the margin")
			}
			if n := calls.Load(); n != 1 {
				t.Fatalf("whisper was called %d times, want 1 (no retry once inside the margin)", n)
			}
		})
	}
}

// HEAD's worker has no giveUp: the same outage is retried to the limit.
func TestFileIntroYieldWait_WithoutGiveUpTheOutageIsRetriedToTheLimit(t *testing.T) {
	origFn, origOutage := fileIntroWhisperFn, fileIntroOutageInterval
	t.Cleanup(func() { fileIntroWhisperFn, fileIntroOutageInterval = origFn, origOutage })
	fileIntroOutageInterval = time.Millisecond
	var calls atomic.Int32
	fileIntroWhisperFn = func(context.Context, map[string]fileIntroJob, func(int, int)) (map[string]fileIntroWhisperResult, error) {
		calls.Add(1)
		return nil, fileIntroOutageErr()
	}
	_, err := (&fileIntroWorker{reporter: &lastProgressReporter{}}).callWhisper(context.Background(), map[string]fileIntroJob{"f1": {Path: "/lib/a.m4b"}})
	if !errors.Is(err, errFileIntroOutage) || errors.Is(err, errFileIntroYieldNow) {
		t.Fatalf("err = %v, want errFileIntroOutage", err)
	}
	if n := calls.Load(); int(n) != fileIntroOutageMaxTries {
		t.Fatalf("calls = %d, want %d", n, fileIntroOutageMaxTries)
	}
}

// A batch whose wait gave up is skipped like one never started: not done, not
// failed, not counted as settled, and the loop reports a clean yield.
func TestFileIntroYieldWait_AGivenUpBatchIsSkippedNotFailedNorCounted(t *testing.T) {
	var afterCalls atomic.Int32
	// A wait only gives up once batch 0 is done (shouldYield requires it), so
	// batch 1 gives up after batch 0 has completed, as it does in a real run.
	batch0 := make(chan struct{})
	l := yieldLoop(2, func(i int) error {
		if i == 1 {
			<-batch0
			return errFileIntroYieldNow
		}
		close(batch0)
		return nil
	})
	l.afterBatch = func(int) { afterCalls.Add(1) }
	prefix, yielded, err := l.run(shortDeadline(t))
	if err != nil || !yielded {
		t.Fatalf("want a clean yield, got yielded=%v err=%v", yielded, err)
	}
	if prefix != 1 {
		t.Fatalf("prefix = %d, want 1 (the given-up batch is not in the prefix)", prefix)
	}
	if n := afterCalls.Load(); n != 1 {
		t.Fatalf("afterBatch ran %d times, want 1 (a given-up batch settled nothing)", n)
	}
}

// Review N8: a continued attempt takes the run id from the cursor, not from the
// attempt's own op id, so the two may differ.
func TestFileIntroYield_NextAttemptKeepsTheCursorsRunIDWhateverItsOwnOpIDIs(t *testing.T) {
	fx := newIntroFx(t)
	fileIntroSlots = func() int { return 1 }
	fx.yieldFiles(2*fileIntroBatchGroups + 1)
	ck := &memCheckpoint{}
	if _, err := fx.yieldRun(shortDeadline(t), fx.yieldEnv(&fileIntroRep{id: "run-A"}, ck, nil, fileIntroYieldMargin), true); !errors.Is(err, tasks.ErrContinueInPlace) {
		t.Fatalf("attempt 1 should yield, got %v", err)
	}
	res, err := fx.yieldRun(context.Background(), fx.yieldEnv(&fileIntroRep{id: "run-B"}, ck, nil, fileIntroYieldMargin), true)
	if err != nil {
		t.Fatal(err)
	}
	if res.RunID != "run-A" || res.Stats == nil || res.Stats.RunOpID != "run-A" {
		t.Fatalf("the continued attempt must keep the run id of the cursor: %+v stats=%+v", res, res.Stats)
	}
}
