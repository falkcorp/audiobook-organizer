// file: internal/plugins/maintenance/chapters_listen.go
// guid: 0558b347-e76a-4a0d-9c5d-ad666e43fabc

package maintenance

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sync/atomic"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/chaptersource"
	"github.com/falkcorp/audiobook-organizer/internal/chapterverify"
)

// Outcomes of a book that was listened to (chapters-provider's detect).
const (
	// cpWouldListen is the preview's row for a book no list can fill.
	cpWouldListen = "would_listen"
	// cpBySilence: the list fits the file, the narrator announces nothing, and
	// the list's chapters start at the narration's pauses.
	cpBySilence = "confirmed_by_silence"
	cpDetected  = "detected"
)

const (
	// A list whose narrator announces nothing is taken on its pauses when at least
	// cpSilenceMinStarts chapter starts were compared and cpSilenceShare of them lie
	// within cpSilenceToleranceSec of one.
	cpSilenceMinStarts    = 3
	cpSilenceShare        = 0.8
	cpSilenceToleranceSec = 1.0
)

// listen finds a book's chapters in its audio when no list could give them. fitted
// is the list that fits the file and that the narration neither confirmed nor
// refuted, nil when there is none.
func (env chaptersProviderEnv) listen(ctx context.Context, c cpCandidate, row chaptersProviderRow, fitted []chapterverify.Chapter, v chapterverify.Verifier, errLogs *atomic.Int64) (chaptersProviderRow, error) {
	row.List, row.Outcome, row.Cause, row.Detail = row.Outcome, "", "", ""
	l := chapterverify.Listener{Transcribe: v.Transcribe, Journal: v.Journal, Cfg: chapterverify.DefaultListenConfig()}
	if !env.Resolves(c.book.Path) {
		row.Outcome, row.Cause = string(chapterverify.OutcomeIncomplete), string(chapterverify.CauseFileMissing)
		return row, nil
	}
	if !env.Live {
		_, order := l.ProbeJobs(c.book)
		row.Outcome = cpWouldListen
		row.Windows += len(order)
		row.AudioSec += int(math.Ceil(c.book.DurationSec))
		return row, nil
	}
	defer tickWhileWaiting(whisperWaitTickInterval, func(elapsed time.Duration) {
		env.heartbeat(fmt.Sprintf("listening for chapters: book %s for %s", c.book.ID, elapsed.Round(time.Second)))
	})()
	// unheard books the cost of one step and reports whether it had no answer.
	unheard := func(h chapterverify.Heard) bool {
		row.Windows += h.Windows
		row.AudioSec += h.AudioSec
		if h.Cause == "" {
			return false
		}
		row.Outcome, row.Cause, row.Detail = string(chapterverify.OutcomeIncomplete), string(h.Cause), h.Detail
		if h.Err != nil && errLogs.Add(1) <= chaptersVerifyMaxErrLogs {
			env.log(slog.LevelWarn, fmt.Sprintf("book %s: the whisper pool did not answer: %v", c.book.ID, h.Err))
		}
		return true
	}

	gaps, h, err := l.FindGaps(ctx, c.book)
	if err != nil {
		return row, err
	}
	if unheard(h) {
		return row, nil
	}
	row.Silences = len(gaps)
	if len(fitted) > 0 {
		var starts int
		row.AtSilence, starts = chapterverify.SilenceSupport(fitted, gaps, cpSilenceToleranceSec)
		if starts >= cpSilenceMinStarts && float64(row.AtSilence) >= cpSilenceShare*float64(starts) {
			c.book.Chapters = fitted
			row.Outcome, row.Chapters = cpBySilence, len(fitted)
			err := env.store(ctx, c, cpSource, &row)
			return row, err
		}
	}

	det, dropped, h, err := l.Detect(ctx, c.book, gaps)
	if err != nil {
		return row, err
	}
	row.SilencesDropped = dropped
	if unheard(h) {
		return row, nil
	}
	row.Heard = len(det.Chapters)
	set, err := chapterverify.DetectedSet(det, c.book.DurationSec)
	var refused *chapterverify.AlignError
	if errors.As(err, &refused) {
		row.Outcome, row.Detail = refused.Reason, refused.Detail
		return row, env.refuse(row, chaptersource.Detected)
	}
	if err != nil {
		return row, err
	}
	c.book.Chapters = set
	row.Outcome, row.Chapters = cpDetected, len(set)
	err = env.store(ctx, c, chaptersource.Detected, &row)
	return row, err
}
