// file: internal/plugins/maintenance/chapters_listen_test.go
// guid: fc0ee7de-e4d4-4299-a765-cc73d4861c1f

package maintenance

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/transcribe"
	"github.com/stretchr/testify/require"
)

// cpQuiet is cpNarrator for a narrator who pauses and announces nothing.
func cpQuiet(ctx context.Context, jobs map[string]transcribe.PathJob, o transcribe.BatchOptions) (map[string]transcribe.BatchResult, error) {
	out, err := cpNarrator(ctx, jobs, o)
	for _, r := range out {
		for i := range r.Segments {
			if slices.Contains(headings, r.Segments[i].Text) {
				r.Segments[i].Text = "The signal lit up the clouds."
			}
		}
	}
	return out, err
}

func (l *cpLib) detect(t *testing.T, heard func(context.Context, map[string]transcribe.PathJob, transcribe.BatchOptions) (map[string]transcribe.BatchResult, error), live bool) (chaptersProviderResult, chaptersProviderRow) {
	t.Helper()
	env := l.env(nil, live)
	env.Transcribe = heard
	res, err := runChaptersProviderCore(context.Background(), chaptersProviderParams{Detect: true}, env)
	require.NoError(t, err)
	if len(res.Rows) == 0 {
		return res, chaptersProviderRow{}
	}
	return res, res.Rows[0]
}

// A book no list fills gets the chapters its narrator announces, and the list's
// refusal goes with it.
func TestChaptersListen_FillsWhatNoListCan(t *testing.T) {
	for name, c := range map[string]struct {
		edit func(*cpLib)
		list string
	}{
		"no ASIN":         {func(l *cpLib) { l.books["bk-a"].ASIN = nil }, cpSkipNoASIN},
		"no list":         {func(l *cpLib) { l.lists = nil }, cpNotFound},
		"another edition": {func(l *cpLib) { l.list("bk-a").RuntimeSec = 2400 }, "runtime_mismatch"},
		"contradicted": {func(l *cpLib) {
			for i := range l.list("bk-a").Chapters {
				l.list("bk-a").Chapters[i].StartSec -= 12
			}
		}, "fail"},
	} {
		t.Run(name, func(t *testing.T) {
			l := newCPLib()
			l.addBook("bk-a", 5)
			c.edit(l)
			res, row := l.detect(t, cpNarrator, true)
			require.Equal(t, map[string]int{cpDetected: 1}, res.Outcomes, "%+v", res.Rows)
			require.Equal(t, c.list, row.List)
			require.Equal(t, len(headings), row.Heard)
			got := l.chapters["bk-a"]
			require.Len(t, got, len(headings)+1)
			require.Equal(t, "Opening", got[0].Title)
			require.Zero(t, got[0].StartSec)
			require.InDelta(t, 101, got[1].StartSec, 0.01)
			require.Equal(t, 3000.0, got[len(got)-1].EndSec)
			for _, ch := range got {
				require.Equal(t, "detected", ch.Source)
			}
			require.Empty(t, l.refusals)

			res = l.run(t, nil, true, chaptersProviderParams{BookIDs: []string{"bk-a"}, Remove: true})
			require.Equal(t, 1, res.Outcomes[cpRemoved])
			require.Empty(t, l.chapters["bk-a"])
		})
	}
}

// A list that checks out is stored as before: nobody listens to the whole file.
func TestChaptersListen_AGoodListComesFirst(t *testing.T) {
	l := newCPLib()
	l.addBook("bk-a", 5)
	_, row := l.detect(t, cpNarrator, true)
	require.Equal(t, "pass", row.Outcome)
	require.Zero(t, row.Silences)
	require.Equal(t, cpSource, l.chapters["bk-a"][0].Source)
}

// A list whose narrator announces nothing is stored when its chapters start at
// the pauses, and not when they start anywhere.
func TestChaptersListen_AnUnannouncedListIsCheckedAgainstThePauses(t *testing.T) {
	l := newCPLib()
	l.addBook("bk-a", 5)
	_, row := l.detect(t, cpQuiet, true)
	require.Equal(t, cpBySilence, row.Outcome, "%+v", row)
	require.Equal(t, 4, row.AtSilence)
	require.Len(t, l.chapters["bk-a"], 5)
	require.Equal(t, cpSource, l.chapters["bk-a"][0].Source)

	l = newCPLib()
	l.addBook("bk-a", 5)
	for i := range l.list("bk-a").Chapters {
		l.list("bk-a").Chapters[i].StartSec += 140
	}
	_, row = l.detect(t, cpQuiet, true)
	require.Equal(t, "no_announcements", row.Outcome, "%+v", row)
	require.Equal(t, "unannounced", row.List)
	require.Empty(t, l.saves)
}

// A book listened to in vain is refused once and not listened to again, until it
// has another ASIN; one refused by its list alone still is.
func TestChaptersListen_IsNotRepeatedInVain(t *testing.T) {
	l := newCPLib()
	l.addBook("bk-a", 5)
	l.list("bk-a").RuntimeSec = 2400
	l.run(t, nil, true, chaptersProviderParams{})
	require.Equal(t, cpSource, l.refusals["bk-a"].AttemptedSource)

	l.asked = nil
	_, row := l.detect(t, cpQuiet, true)
	require.Equal(t, "no_announcements", row.Outcome)
	require.Equal(t, cpSkipRefused, row.List)
	require.Empty(t, l.asked, "a list refused before is not looked up again")
	require.Equal(t, "detected", l.refusals["bk-a"].AttemptedSource)

	res, _ := l.detect(t, cpQuiet, true)
	require.Equal(t, map[string]int{cpSkipRefused: 1}, res.Skipped)
	require.Equal(t, 1, l.run(t, nil, false, chaptersProviderParams{Detect: true, BookIDs: []string{"bk-a"}}).Selected, "a named book is taken again")
	other := cpASIN
	l.books["bk-a"].ASIN = &other
	res, _ = l.detect(t, cpQuiet, false)
	require.Equal(t, 1, res.Selected)
}

// A worker that does not answer is no verdict, and a provider that does not is no
// reason to listen.
func TestChaptersListen_TroubleIsAskedAgain(t *testing.T) {
	l := newCPLib()
	l.addBook("bk-a", 5)
	l.books["bk-a"].ASIN = nil
	env := l.env(nil, true)
	env.Transcribe = func(context.Context, map[string]transcribe.PathJob, transcribe.BatchOptions) (map[string]transcribe.BatchResult, error) {
		return nil, errors.New("no route to the worker")
	}
	res, err := runChaptersProviderCore(context.Background(), chaptersProviderParams{Detect: true}, env)
	require.ErrorContains(t, err, "try again later")
	require.Equal(t, map[string]int{"incomplete": 1}, res.Outcomes)
	require.Empty(t, l.refusals)

	l = newCPLib()
	l.addBook("bk-a", 5)
	l.addBook("bk-b", 5)
	l.lists[*l.books["bk-a"].ASIN], l.failing = &metadata.ChapterList{}, errors.New("bad gateway")
	res, err = runChaptersProviderCore(context.Background(), chaptersProviderParams{Detect: true}, l.env(nil, true))
	require.Error(t, err)
	require.Equal(t, map[string]int{cpFetchFailed: 2}, res.Outcomes)

	env = l.env(nil, true)
	env.PreflightListen = func(context.Context) error { return errors.New("no worker looks for silences") }
	_, err = runChaptersProviderCore(context.Background(), chaptersProviderParams{Detect: true}, env)
	require.ErrorContains(t, err, "looks for silences")
}

// A preview costs the listening and calls no worker.
func TestChaptersListen_PreviewCallsNoWorker(t *testing.T) {
	l := newCPLib()
	l.addBook("bk-a", 5)
	l.books["bk-a"].ASIN = nil
	_, row := l.detect(t, func(context.Context, map[string]transcribe.PathJob, transcribe.BatchOptions) (map[string]transcribe.BatchResult, error) {
		t.Error("a preview called the worker")
		return nil, nil
	}, false)
	require.Equal(t, cpWouldListen, row.Outcome)
	require.Equal(t, 3000, row.AudioSec)
	require.Equal(t, 6, row.Windows)
	require.Empty(t, l.saves)
}
