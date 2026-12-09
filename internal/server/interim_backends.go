// file: internal/server/interim_backends.go
// version: 0.2.1
// guid: cac4c80d-b98c-469e-a0d8-8552882b6c01
// last-edited: 2026-12-07

package server

import (
	"context"
	"errors"
	"fmt"
	"strings"

	coreai "github.com/falkcorp/mediacore/integrations/ai"
	"github.com/falkcorp/mediacore/integrations/providerhttp"
	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/metadata"
)

// The interim backends of the two late-owner core kinds that are still
// interim (05-tasks 5T.8.2, F5-18 commit 2): release-holds and AI batch poll
// each run over the one-method backend core's kernel registers the kind over.
// They are late-bound: Options (which names them) runs before the books server
// exists, so each resolves the server through get when a run starts and
// refuses a run that starts before there is one, rather than holding a nil.
//
// Each wraps what HEAD's operation body already does, so a flip changes who
// calls it and not what it does. F7 moves each into its owner and deletes the
// interface and this adapter. The third, the diagnostics export, is native
// since F8-04a: books contributes sections to core's bundle
// (diagnostics_sections.go).

// ErrInterimNoServer is the refusal of an interim run that starts before the
// books server is built.
var ErrInterimNoServer = errors.New("server: the interim backend ran before the books server was built")

// InterimBackends is the two backends, ready to be handed to core's options.
type InterimBackends struct {
	Holds providerhttp.InterimHolds
	Poll  coreai.InterimPoll
}

// NewInterimBackends returns the two backends over the server get resolves
// when a run starts. get returns nil until the server exists.
func NewInterimBackends(get func() *Server) InterimBackends {
	return InterimBackends{
		Holds: interimHolds{get: get},
		Poll:  interimPoll{get: get},
	}
}

// ---- release-holds ------------------------------------------------------

// holdRegistry is the part of metadata.ThrottleRegistry the release uses.
type holdRegistry interface {
	List() []metadata.ProviderThrottle
	ReleaseHold(providerID string) (metadata.ProviderThrottle, bool, error)
}

type interimHolds struct{ get func() *Server }

func (h interimHolds) ReleaseHolds(rc *tasks.RC, p providerhttp.ReleaseHoldsParams) (providerhttp.ReleaseHoldsResult, error) {
	if h.get() == nil {
		return providerhttp.ReleaseHoldsResult{}, ErrInterimNoServer
	}
	return releaseHolds(rc, metadata.DefaultThrottleRegistry(), p)
}

// releaseHolds is maintenance.throttle-reset's body (runThrottleResetOn) for a
// native run: the same listing, the same optional provider (empty is every active
// hold; a provider with no active hold is an error naming what is held), and in a
// Live run the same ReleaseHold call per hold. A Preview run lists and releases
// nothing.
func releaseHolds(rc *tasks.RC, reg holdRegistry, p providerhttp.ReleaseHoldsParams) (providerhttp.ReleaseHoldsResult, error) {
	provider := strings.TrimSpace(p.Provider)
	holds := reg.List()
	if provider != "" {
		var match []metadata.ProviderThrottle
		held := make([]string, 0, len(holds))
		for _, h := range holds {
			held = append(held, h.ProviderID)
			if h.ProviderID == provider {
				match = append(match, h)
			}
		}
		if len(match) == 0 {
			names := "none"
			if len(held) > 0 {
				names = strings.Join(held, ", ")
			}
			return providerhttp.ReleaseHoldsResult{}, fmt.Errorf("release-holds: provider %q has no active hold (held: %s)", provider, names)
		}
		holds = match
	}
	res := providerhttp.ReleaseHoldsResult{Listed: len(holds)}
	live := rc.Mode() == tasks.ModeLive
	failed := 0
	for _, h := range holds {
		rc.Log().Info("provider hold",
			"provider", h.ProviderID, "class", string(h.Reason), "reason", h.Detail, "until", h.Until.UTC().Format("2006-01-02T15:04:05Z07:00"))
		if !live {
			continue
		}
		if err := rc.Context().Err(); err != nil {
			return res, err
		}
		_, released, err := reg.ReleaseHold(h.ProviderID)
		switch {
		case err != nil:
			failed++
			rc.Log().Warn("could not release provider hold", "provider", h.ProviderID, "error", err)
		case released:
			res.Released++
			// !released with no error: the hold expired or a successful call
			// released it between the listing and here, so it is already gone.
		}
	}
	if failed > 0 {
		return res, fmt.Errorf("release-holds: %d of %d holds could not be released", failed, len(holds))
	}
	return res, nil
}

// ---- ai batch poll ------------------------------------------------------

// batchPollSource is the part of BatchPoller the poll uses.
type batchPollSource interface {
	Poll(ctx context.Context) (int, error)
	// Pending is Poll's listing with no side effect: what a Preview run reads.
	Pending(ctx context.Context) (int, error)
}

type interimPoll struct{ get func() *Server }

func (p interimPoll) PollBatches(rc *tasks.RC, _ coreai.BatchPollParams) (coreai.BatchPollResult, error) {
	s := p.get()
	if s == nil {
		return coreai.BatchPollResult{}, ErrInterimNoServer
	}
	// A nil *BatchPoller held in the interface would not be nil: say "none"
	// with the untyped nil pollBatches tests for.
	var bp batchPollSource
	if s.batchPoller != nil {
		bp = s.batchPoller
	}
	return pollBatches(rc, bp)
}

// pollBatches is HEAD's scheduler hook (SchedulerDeps.PollBatches) for a native
// run: no batch poller is a run that did nothing, not an error, as the hook's
// "may be nil when no batch poller is configured" says. The poller's count is
// the jobs it advanced (in a Preview run, the jobs a Live run would advance, read
// without dispatching any); staging each ready job's apply as an app run belongs to
// the native body F7 writes, so ApplyStaged and Failed stay zero here.
func pollBatches(rc *tasks.RC, bp batchPollSource) (coreai.BatchPollResult, error) {
	if bp == nil {
		return coreai.BatchPollResult{}, nil
	}
	if rc.Mode() != tasks.ModeLive {
		// A Preview run lists the jobs and dispatches no handler: Polled is how
		// many a Live run would hand to one.
		n, err := bp.Pending(rc.Context())
		return coreai.BatchPollResult{Polled: n}, err
	}
	n, err := bp.Poll(rc.Context())
	return coreai.BatchPollResult{Polled: n}, err
}
