// file: internal/server/local_llm_fallback.go
// guid: 348616b2-c975-42a9-ab37-ea3df393abc1

package server

import (
	"context"
	"errors"
	"net"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/books/aitypes"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
	"github.com/falkcorp/mediacore/integrations"
	coreai "github.com/falkcorp/mediacore/integrations/ai"
)

// localLLMFallback is the scanner's AI parser with the last step of the
// fallback: when no endpoint could serve a batch and one of the configured
// endpoints is the Ollama this server manages, it starts that Ollama and asks
// once more. It does nothing on an install with no such endpoint, or whose
// Ollama tool is disabled or missing. It never downloads a model.
type localLLMFallback struct {
	scanner.AIParser
	daemon func() localLLM // nil when this server manages no Ollama
	ai     AIServices

	mu      sync.Mutex
	release func() // the lease on the daemon, nil when none is held
	calls   int    // calls in flight
	early   int    // those that began without the lease and have not cleared
	cleared int    // how often a start's cooldowns were cleared
	idle    *time.Timer
}

// localLLM is what the fallback needs of tools.OllamaDaemon.
type localLLM interface {
	Port() int
	Answers(ctx context.Context) bool
	Acquire(ctx context.Context) (release func(), err error)
}

// managedLLM is the managed Ollama, or nil.
func (s *Server) managedLLM() localLLM {
	if d := s.ollamaDaemon.Load(); d != nil {
		return d
	}
	return nil
}

// localLLMIdle is how long the started Ollama outlives the last batch. It spans
// the pauses between a run's batches and between queued runs.
const localLLMIdle = 5 * time.Minute

// localLLMStart bounds one start, which has its own deadline: the batch's may
// be spent by the time every other endpoint has failed.
const localLLMStart = 20 * time.Second

// ParseBatch implements scanner.AIParser.
func (f *localLLMFallback) ParseBatch(ctx context.Context, filenames []string) ([]*aitypes.ParsedMetadata, error) {
	held := f.begin()
	defer func() { f.end(held) }()
	res, err := f.ask(ctx, filenames)
	if err == nil || errors.Is(ctx.Err(), context.Canceled) || !noEndpointServed(ctx, err) {
		return res, err
	}
	refs := f.managedEndpoints()
	if len(refs) == 0 {
		return res, err
	}
	// Already running for this call, and it still failed: nothing left to start.
	if held && f.daemon().Answers(context.WithoutCancel(ctx)) {
		return res, err
	}
	if serr := f.start(ctx); serr != nil {
		aiServicesLog.Warn("no AI endpoint answered and the local model server did not start: %v", serr)
		return res, err
	}
	f.clearBench(refs, held)
	held = true
	if ctx.Err() != nil {
		return res, err // too late for this batch; the next one finds it running
	}
	return f.ask(ctx, filenames)
}

// maxStaleBenchAsks bounds how often one call is asked again over a stale
// cooldown.
const maxStaleBenchAsks = 3

// ask is one ParseBatch, asked again when only a stale cooldown kept it from
// the started server: a batch that had tried the server before it ran can report
// that failure after another batch started it.
func (f *localLLMFallback) ask(ctx context.Context, filenames []string) ([]*aitypes.ParsedMetadata, error) {
	for n := 1; ; n++ {
		starts := f.startsCleared()
		res, err := f.AIParser.ParseBatch(ctx, filenames)
		if err == nil || n == maxStaleBenchAsks || ctx.Err() != nil || !noEndpointServed(ctx, err) || !f.benchMayBeStale(starts) {
			return res, err
		}
		refs := f.managedEndpoints()
		if len(refs) == 0 || tried(err, refs) {
			return res, err
		}
		for _, ref := range refs {
			f.ai.Router.ClearBench(ref)
		}
	}
}

// tried reports whether err is from a call that did ask one of refs.
func tried(err error, refs []integrations.Ref) bool {
	ex, ok := errors.AsType[*coreai.ExhaustedError](err)
	return ok && slices.ContainsFunc(ex.Attempts, func(a coreai.AttemptError) bool { return slices.Contains(refs, a.Endpoint) })
}

// clearBench ends the cooldown the server's endpoints got while it was not
// running. The call now counts as one with the lease.
func (f *localLLMFallback) clearBench(refs []integrations.Ref, held bool) {
	for _, ref := range refs {
		f.ai.Router.ClearBench(ref)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cleared++
	if !held {
		f.early--
	}
}

func (f *localLLMFallback) startsCleared() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cleared
}

// benchMayBeStale reports whether a cooldown seen since cleared was read can be
// from before the server ran: a call that began without it is still in flight,
// or has cleared its own since. Any other cooldown is the running server's own
// failure and stands.
func (f *localLLMFallback) benchMayBeStale(cleared int) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.release != nil && (f.early > 0 || f.cleared != cleared)
}

// noEndpointServed reports whether err is that no endpoint could serve the
// call, as opposed to one that answered badly.
func noEndpointServed(ctx context.Context, err error) bool {
	if errors.Is(err, coreai.ErrNoCapableEndpoint) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return true
	}
	_, exhausted := errors.AsType[*coreai.ExhaustedError](err)
	return exhausted
}

// managedEndpoints is the enabled endpoints that serve filename parsing from the
// address the managed Ollama listens on.
func (f *localLLMFallback) managedEndpoints() []integrations.Ref {
	d := f.daemon()
	if d == nil || f.ai.Registry == nil || f.ai.Router == nil {
		return nil
	}
	var refs []integrations.Ref
	for inst := range f.ai.Registry.Instances(integrations.KindAI) {
		raw, _ := inst.Settings["url"].(string)
		if inst.Enabled && isLoopbackPort(raw, d.Port()) && ticks(inst.Settings["capabilities"], "books.filename_parse") {
			refs = append(refs, inst.Ref)
		}
	}
	return refs
}

func isLoopbackPort(raw string, port int) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Port() != strconv.Itoa(port) {
		return false
	}
	ip := net.ParseIP(u.Hostname())
	return u.Hostname() == "localhost" || ip != nil && ip.IsLoopback()
}

func ticks(capabilities any, id string) bool {
	switch c := capabilities.(type) {
	case []any:
		return slices.Contains(c, any(id))
	case []string:
		return slices.Contains(c, id)
	}
	return false
}

// start makes sure the daemon runs and holds a lease on it. A concurrent batch
// may have done so already, which costs one health check.
func (f *localLLMFallback) start(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), localLLMStart)
	defer cancel()
	release, err := f.daemon().Acquire(sctx)
	if err != nil {
		return err
	}
	if f.release != nil {
		f.release()
	} else {
		logger.InfoCtx(ctx, "no AI endpoint answered: using the local model server")
	}
	f.release = release
	return nil
}

// begin counts a call in and reports whether the daemon was already leased.
func (f *localLLMFallback) begin() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.idle != nil {
		f.idle.Stop()
		f.idle = nil
	}
	if f.release == nil {
		f.early++
	}
	return f.release != nil
}

// end counts a call out, held being begin's answer; the last one starts the
// idle clock.
func (f *localLLMFallback) end(held bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !held {
		f.early--
	}
	if f.calls--; f.calls == 0 && f.release != nil {
		f.idle = time.AfterFunc(localLLMIdle, f.letGo)
	}
}

// letGo releases the daemon if still no call is in flight.
func (f *localLLMFallback) letGo() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.calls == 0 && f.release != nil {
		f.release()
		f.release = nil
	}
}
