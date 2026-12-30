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
	defer f.end()
	res, err := f.AIParser.ParseBatch(ctx, filenames)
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
	for _, ref := range refs {
		f.ai.Router.ClearBench(ref)
	}
	if ctx.Err() != nil {
		return res, err // too late for this batch; the next one finds it running
	}
	return f.AIParser.ParseBatch(ctx, filenames)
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
	return f.release != nil
}

// end counts a call out; the last one starts the idle clock.
func (f *localLLMFallback) end() {
	f.mu.Lock()
	defer f.mu.Unlock()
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
