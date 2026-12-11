// file: internal/server/interim_backends_test.go
// version: 0.1.2
// guid: f7e34fd7-50ee-457e-93dc-7cc281bd2717
// last-edited: 2026-12-07

package server

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	coreai "github.com/falkcorp/mediacore/integrations/ai"
	"github.com/falkcorp/mediacore/integrations/providerhttp"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/tasks/taskstest"

	"github.com/falkcorp/audiobook-organizer/internal/metadata"
)

// interimRun is a FakeRun whose mode, actor and id the cell chooses.
type interimRun struct {
	*taskstest.FakeRun
	mode  tasks.Mode
	actor tasks.Actor
	id    tasks.RunID
}

func (r interimRun) Mode() tasks.Mode   { return r.mode }
func (r interimRun) Actor() tasks.Actor { return r.actor }
func (r interimRun) RunID() tasks.RunID { return r.id }

func newInterimRC(t *testing.T, kind tasks.Kind, mode tasks.Mode, actor tasks.Actor, id string) *tasks.RC {
	t.Helper()
	return tasks.NewRC(interimRun{FakeRun: taskstest.NewFakeRun(t.Context(), kind), mode: mode, actor: actor, id: tasks.RunID(id)})
}

// A run that starts before the server exists is refused by every backend, not
// served from a nil.
func TestInterimBackends_NoServerRefusesEveryRun(t *testing.T) {
	b := NewInterimBackends(func() *Server { return nil })
	rc := newInterimRC(t, "core.test", tasks.ModeLive, tasks.Actor{UserID: "bruce"}, "run-1")

	_, err := b.Holds.ReleaseHolds(rc, providerhttp.ReleaseHoldsParams{})
	assert.ErrorIs(t, err, ErrInterimNoServer, "holds")
	_, err = b.Poll.PollBatches(rc, coreai.BatchPollParams{})
	assert.ErrorIs(t, err, ErrInterimNoServer, "poll")
}

// ---- release-holds ----------------------------------------------------------

type fakeHolds struct {
	holds    []metadata.ProviderThrottle
	failFor  map[string]error
	gone     map[string]bool
	released []string
}

func (f *fakeHolds) List() []metadata.ProviderThrottle { return f.holds }
func (f *fakeHolds) ReleaseHold(id string) (metadata.ProviderThrottle, bool, error) {
	if err := f.failFor[id]; err != nil {
		return metadata.ProviderThrottle{}, false, err
	}
	if f.gone[id] {
		return metadata.ProviderThrottle{}, false, nil
	}
	f.released = append(f.released, id)
	return metadata.ProviderThrottle{ProviderID: id}, true, nil
}

func holdsFixture() *fakeHolds {
	until := time.Now().Add(time.Hour)
	return &fakeHolds{holds: []metadata.ProviderThrottle{
		{ProviderID: "audible", Reason: "rate_limit", Until: until},
		{ProviderID: "openlibrary", Reason: "quota", Until: until},
		{ProviderID: "googlebooks", Reason: "quota", Until: until},
	}}
}

func holdsRC(t *testing.T, mode tasks.Mode) *tasks.RC {
	t.Helper()
	return newInterimRC(t, "core.integrations.release-holds", mode, tasks.Actor{UserID: "bruce"}, "r")
}

func provider(id string) providerhttp.ReleaseHoldsParams {
	return providerhttp.ReleaseHoldsParams{Provider: id}
}

// A Live run releases the one provider it names and leaves every other hold in force.
func TestInterimHolds_LiveReleasesOnlyTheNamedProvider(t *testing.T) {
	f := holdsFixture()
	res, err := releaseHolds(holdsRC(t, tasks.ModeLive), f, provider("openlibrary"))
	require.NoError(t, err)
	assert.Equal(t, providerhttp.ReleaseHoldsResult{Listed: 1, Released: 1}, res)
	assert.Equal(t, []string{"openlibrary"}, f.released, "a hold of another provider was released")
}

// A hold that expired between the listing and the release is already gone.
func TestInterimHolds_AHoldGoneBetweenListingAndReleaseCountsNothing(t *testing.T) {
	f := holdsFixture()
	f.gone = map[string]bool{"openlibrary": true}
	res, err := releaseHolds(holdsRC(t, tasks.ModeLive), f, provider("openlibrary"))
	require.NoError(t, err)
	assert.Equal(t, providerhttp.ReleaseHoldsResult{Listed: 1}, res)
}

// A Preview run lists the provider's hold and releases nothing.
func TestInterimHolds_PreviewReleasesNothing(t *testing.T) {
	f := holdsFixture()
	res, err := releaseHolds(holdsRC(t, tasks.ModePreview), f, provider("audible"))
	require.NoError(t, err)
	assert.Equal(t, providerhttp.ReleaseHoldsResult{Listed: 1}, res)
	assert.Empty(t, f.released, "a Preview run released a hold")
}

// A hold that cannot be released fails the run.
func TestInterimHolds_AFailedReleaseFailsTheRun(t *testing.T) {
	f := holdsFixture()
	f.failFor = map[string]error{"audible": errors.New("store closed")}
	res, err := releaseHolds(holdsRC(t, tasks.ModeLive), f, provider("audible"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "1 of 1")
	assert.Zero(t, res.Released)
}

// A cancelled run stops before the release.
func TestInterimHolds_CancelStopsBeforeTheRelease(t *testing.T) {
	f := holdsFixture()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	rc := tasks.NewRC(interimRun{FakeRun: taskstest.NewFakeRun(ctx, "core.x"), mode: tasks.ModeLive, actor: tasks.Actor{UserID: "bruce"}, id: "r"})
	_, err := releaseHolds(rc, f, provider("audible"))
	require.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, f.released)
}

// An empty provider is every active hold, as at HEAD, in a Live run; a blank one
// is the same, and a Preview run with none releases nothing.
func TestInterimHolds_NoProviderIsEveryHold(t *testing.T) {
	for _, name := range []string{"", "  \t"} {
		f := holdsFixture()
		res, err := releaseHolds(holdsRC(t, tasks.ModeLive), f, provider(name))
		require.NoError(t, err, "provider %q", name)
		assert.Equal(t, providerhttp.ReleaseHoldsResult{Listed: 3, Released: 3}, res)
		assert.Equal(t, []string{"audible", "openlibrary", "googlebooks"}, f.released)
	}
	f := holdsFixture()
	res, err := releaseHolds(holdsRC(t, tasks.ModePreview), f, provider(""))
	require.NoError(t, err)
	assert.Equal(t, providerhttp.ReleaseHoldsResult{Listed: 3}, res)
	assert.Empty(t, f.released)
}

// A provider with no active hold is an error that names what is held, as at HEAD,
// and releases nothing.
func TestInterimHolds_AProviderWithNoHoldIsAnError(t *testing.T) {
	f := holdsFixture()
	_, err := releaseHolds(holdsRC(t, tasks.ModeLive), f, provider("hardcover"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), `provider "hardcover" has no active hold`)
	assert.Contains(t, err.Error(), "audible, openlibrary, googlebooks")
	assert.Empty(t, f.released)
}

// ---- ai batch poll ----------------------------------------------------------

type fakePoller struct {
	n   int
	err error
	// pending is what Pending reports; polls and listings count the calls.
	pending int
	polls   *int
	pends   *int
}

func (f fakePoller) Poll(context.Context) (int, error) {
	if f.polls != nil {
		*f.polls++
	}
	return f.n, f.err
}

func (f fakePoller) Pending(context.Context) (int, error) {
	if f.pends != nil {
		*f.pends++
	}
	return f.pending, f.err
}

func TestInterimPoll_NoPollerIsARunThatDidNothing(t *testing.T) {
	rc := newInterimRC(t, "core.ai.batch-poll", tasks.ModeLive, tasks.Actor{System: "scheduler"}, "r")
	res, err := pollBatches(rc, nil)
	require.NoError(t, err)
	assert.Equal(t, coreai.BatchPollResult{}, res)

	// Through the adapter, on a server that has no batch poller: a nil
	// *BatchPoller held in the interface must not be called.
	b := NewInterimBackends(func() *Server { return &Server{} })
	res, err = b.Poll.PollBatches(rc, coreai.BatchPollParams{})
	require.NoError(t, err)
	assert.Equal(t, coreai.BatchPollResult{}, res)
}

func TestInterimPoll_ReportsPolledAndPassesTheError(t *testing.T) {
	rc := newInterimRC(t, "core.ai.batch-poll", tasks.ModeLive, tasks.Actor{System: "scheduler"}, "r")
	res, err := pollBatches(rc, fakePoller{n: 4})
	require.NoError(t, err)
	assert.Equal(t, 4, res.Polled)

	boom := errors.New("openai: 502")
	res, err = pollBatches(rc, fakePoller{n: 1, err: boom})
	require.ErrorIs(t, err, boom)
	assert.Equal(t, 1, res.Polled)
}

// A Preview run of the poll lists the jobs and dispatches no handler: Poll
// reconciles, claims and runs handlers, so a Preview that reached it would apply a
// completed batch. A Live run still polls.
func TestInterimPoll_PreviewDispatchesNothing(t *testing.T) {
	for _, mode := range []tasks.Mode{tasks.ModePreview, tasks.Mode(0)} {
		polls, pends := 0, 0
		rc := newInterimRC(t, "core.ai.batch-poll", mode, tasks.Actor{UserID: "bruce"}, "r")
		res, err := pollBatches(rc, fakePoller{n: 4, pending: 2, polls: &polls, pends: &pends})
		require.NoError(t, err)
		assert.Zero(t, polls, "mode %v: a run that is not Live dispatched a handler", mode)
		assert.Equal(t, 1, pends, "mode %v: the listing is what it reads", mode)
		assert.Equal(t, 2, res.Polled, "mode %v: Polled is what a Live run would hand to a handler", mode)
	}
	polls, pends := 0, 0
	rc := newInterimRC(t, "core.ai.batch-poll", tasks.ModeLive, tasks.Actor{System: "scheduler"}, "r")
	res, err := pollBatches(rc, fakePoller{n: 4, pending: 2, polls: &polls, pends: &pends})
	require.NoError(t, err)
	assert.Equal(t, 1, polls)
	assert.Zero(t, pends)
	assert.Equal(t, 4, res.Polled)
}

// The app's release-holds backend is the interim one, never the native
// providerhttp.Registry: the native body refuses a named provider (F7-09 (a)),
// and HEAD's task takes one. Wiring the Registry here before that filter exists
// would turn a named release into a refusal for every operator.
func TestInterimBackends_HoldsIsNotTheNativeRegistry(t *testing.T) {
	b := NewInterimBackends(func() *Server { return nil })
	_, native := b.Holds.(*providerhttp.Registry)
	assert.False(t, native, "Holds is %T; the native Registry cannot release one provider's holds yet", b.Holds)
	_, interim := b.Holds.(interimHolds)
	assert.True(t, interim, "Holds is %T, want the interim body", b.Holds)
}
