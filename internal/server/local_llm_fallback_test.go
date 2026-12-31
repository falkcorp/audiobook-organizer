// file: internal/server/local_llm_fallback_test.go
// guid: 8bb66418-657b-4e4d-86a3-9bd725695b21

package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/books/aicall"
	"github.com/falkcorp/audiobook-organizer/internal/books/aicall/aicalltest"
	"github.com/falkcorp/audiobook-organizer/internal/books/aitypes"
	coreai "github.com/falkcorp/mediacore/integrations/ai"
)

// fakeLLM is a local model server on one port that answers filename batches
// while it is started.
type fakeLLM struct {
	t       *testing.T
	port    int
	mu      sync.Mutex
	srv     *http.Server
	l       net.Listener
	starts  int
	users   int
	fail    error
	content string // the reply; a parse of one file by default
}

func newFakeLLM(t *testing.T) *fakeLLM {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()
	f := &fakeLLM{t: t, port: l.Addr().(*net.TCPAddr).Port, content: `{"results":[{"title":"Year One","confidence":"high"}]}`}
	t.Cleanup(f.crash)
	return f
}

func (f *fakeLLM) Port() int { return f.port }

func (f *fakeLLM) Answers(context.Context) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.srv != nil
}

func (f *fakeLLM) crash() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.srv != nil {
		_ = f.srv.Close()
		_ = f.l.Close() // Serve may not have taken it yet
		f.srv = nil
		// The harness's client: a server that restarts for real is gone long
		// enough for its pooled connections to be seen closed.
		http.DefaultTransport.(*http.Transport).CloseIdleConnections()
	}
}

func (f *fakeLLM) Acquire(context.Context) (func(), error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return nil, f.fail
	}
	if f.srv == nil {
		l, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(f.port)))
		if err != nil {
			return nil, err
		}
		f.starts++
		f.l = l
		f.srv = &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			_, _ = io.Copy(io.Discard, req.Body) // an early reply can break the client's write
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "x", "object": "chat.completion", "created": 1, "model": "m",
				"choices": []map[string]any{{"index": 0, "finish_reason": "stop",
					"message": map[string]any{"role": "assistant", "content": f.content}}},
			})
		})}
		go func(s *http.Server) { _ = s.Serve(l) }(f.srv)
	}
	f.users++
	return func() {
		f.mu.Lock()
		f.users--
		last := f.users == 0
		f.mu.Unlock()
		if last {
			f.crash()
		}
	}, nil
}

func (f *fakeLLM) url() string { return "http://127.0.0.1:" + strconv.Itoa(f.port) + "/v1" }

func newFallback(t *testing.T, d localLLM, eps ...aicalltest.Endpoint) *localLLMFallback {
	t.Helper()
	h := aicalltest.New(t, aicall.Options{}, eps...)
	f := &localLLMFallback{AIParser: h.Layer, daemon: func() localLLM { return d },
		ai: AIServices{Layer: h.Layer, Router: h.Router, Registry: h.Registry}}
	t.Cleanup(f.letGo)
	return f
}

var oneFile = []string{"gotham.m4b"}

// The hosted endpoint is down and so is the local one: the local model server
// is started and answers the same batch, then stays for the next ones.
func TestLocalLLMFallback_StartsTheManagedServer(t *testing.T) {
	d := newFakeLLM(t)
	f := newFallback(t, d,
		aicalltest.TextEndpoint("hosted", "http://127.0.0.1:1/v1", "big"),
		aicalltest.TextEndpoint("local", d.url(), "small"))
	res, err := f.ParseBatch(t.Context(), oneFile)
	require.NoError(t, err)
	require.Equal(t, "Year One", res[0].Title)
	_, err = f.ParseBatch(t.Context(), oneFile)
	require.NoError(t, err)
	require.Equal(t, 1, d.starts)
	require.NotNil(t, f.idle, "no idle clock after the last batch")

	f.letGo()
	require.False(t, d.Answers(t.Context()), "kept running after the idle time")
	_, err = f.ParseBatch(t.Context(), oneFile)
	require.NoError(t, err)
	require.Equal(t, 2, d.starts)
}

// Batches that fail together share one start and are all answered; a crash
// under the lease is a new start.
func TestLocalLLMFallback_ConcurrentAndCrash(t *testing.T) {
	d := newFakeLLM(t)
	f := newFallback(t, d, aicalltest.TextEndpoint("local", d.url(), "small"))
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Go(func() { _, errs[i] = f.ParseBatch(t.Context(), oneFile) })
	}
	wg.Wait()
	require.NoError(t, errors.Join(errs...))
	require.Equal(t, 1, d.starts)
	require.Equal(t, 1, d.users)

	d.crash()
	_, err := f.ParseBatch(t.Context(), oneFile)
	require.NoError(t, err)
	require.Equal(t, 2, d.starts)
}

// scriptedParser answers its calls with the scripted functions, by file name.
type scriptedParser struct {
	mu    sync.Mutex
	steps map[string][]func() error
	asked map[string]int
}

func (*scriptedParser) IsEnabled() bool { return true }

func (p *scriptedParser) ParseBatch(_ context.Context, names []string) ([]*aitypes.ParsedMetadata, error) {
	p.mu.Lock()
	step := p.steps[names[0]][min(p.asked[names[0]], len(p.steps[names[0]])-1)]
	p.asked[names[0]]++
	p.mu.Unlock()
	return nil, step()
}

// A batch that tried the server before it ran can report that after another
// batch started it. The cooldown it leaves is stale and is asked past; one the
// running server earned stands.
func TestLocalLLMFallback_StaleCooldown(t *testing.T) {
	cooling := func() error { return &coreai.NoCapableEndpointError{} }
	ok := func() error { return nil }
	d := newFakeLLM(t)
	f := newFallback(t, d, aicalltest.TextEndpoint("local", d.url(), "small"))
	lateIn, lateGo := make(chan struct{}), make(chan struct{})
	p := &scriptedParser{asked: map[string]int{}, steps: map[string][]func() error{
		"late":  {func() error { close(lateIn); <-lateGo; return cooling() }, ok},
		"first": {cooling, cooling, ok},
		"alone": {cooling},
	}}
	f.AIParser = p

	lateErr := make(chan error, 1)
	go func() { _, err := f.ParseBatch(t.Context(), []string{"late"}); lateErr <- err }()
	<-lateIn
	_, err := f.ParseBatch(t.Context(), []string{"first"})
	close(lateGo)
	require.NoError(t, err, "a stale cooldown failed the batch that started the server")
	require.NoError(t, <-lateErr)
	require.Equal(t, 1, d.starts)

	_, err = f.ParseBatch(t.Context(), []string{"alone"})
	require.Error(t, err)
	require.Equal(t, 1, p.asked["alone"], "the running server's own cooldown was cleared")
	f.letGo()
	_, err = f.ParseBatch(t.Context(), []string{"alone"})
	require.Error(t, err)
	require.Equal(t, 3, p.asked["alone"], "one ask before the start and one after")
}

// Nothing is started when it could not help.
func TestLocalLLMFallback_LeavesOtherFailuresAlone(t *testing.T) {
	t.Run("no endpoint uses it", func(t *testing.T) {
		d := newFakeLLM(t)
		f := newFallback(t, d, aicalltest.TextEndpoint("hosted", "http://127.0.0.1:1/v1", "big"))
		_, err := f.ParseBatch(t.Context(), oneFile)
		require.Error(t, err)
		require.Zero(t, d.starts)
	})
	t.Run("capability not ticked", func(t *testing.T) {
		d := newFakeLLM(t)
		ep := aicalltest.TextEndpoint("local", d.url(), "small")
		ep.Settings.Capabilities = []string{"books.author_review"}
		_, err := newFallback(t, d, ep).ParseBatch(t.Context(), oneFile)
		require.Error(t, err)
		require.Zero(t, d.starts)
	})
	t.Run("no managed server", func(t *testing.T) {
		f := newFallback(t, nil, aicalltest.TextEndpoint("local", "http://127.0.0.1:1/v1", "small"))
		_, err := f.ParseBatch(t.Context(), oneFile)
		require.Error(t, err)
	})
	t.Run("cancelled", func(t *testing.T) {
		d := newFakeLLM(t)
		f := newFallback(t, d, aicalltest.TextEndpoint("local", d.url(), "small"))
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := f.ParseBatch(ctx, oneFile)
		require.Error(t, err)
		require.Zero(t, d.starts)
	})
	t.Run("start fails", func(t *testing.T) {
		d := newFakeLLM(t)
		d.fail = errors.New("no such binary")
		f := newFallback(t, d, aicalltest.TextEndpoint("local", d.url(), "small"))
		_, err := f.ParseBatch(t.Context(), oneFile)
		require.Error(t, err)
		require.NotErrorIs(t, err, d.fail, "the caller classifies the AI's error, not the start's")
	})
}

// A deadline spent on the other endpoints still starts the server, so the next
// batch finds it.
func TestLocalLLMFallback_SpentDeadlineHelpsTheNextBatch(t *testing.T) {
	d := newFakeLLM(t)
	f := newFallback(t, d, aicalltest.TextEndpoint("local", d.url(), "small"))
	ctx, cancel := context.WithTimeout(t.Context(), 0)
	defer cancel()
	_, err := f.ParseBatch(ctx, oneFile)
	require.Error(t, err)
	require.Equal(t, 1, d.starts)
	_, err = f.ParseBatch(t.Context(), oneFile)
	require.NoError(t, err)
}

func TestIsLoopbackPort(t *testing.T) {
	for raw, want := range map[string]bool{
		"http://127.0.0.1:11434/v1": true, "http://localhost:11434": true, "http://[::1]:11434/v1": true,
		"http://127.0.0.1:8080/v1": false, "http://192.0.2.7:11434/v1": false, "http://gotham:11434": false, "": false,
	} {
		require.Equal(t, want, isLoopbackPort(raw, 11434), raw)
	}
}

// An endpoint that takes the request and never answers uses up its own share of
// the batch's time, not all of it: the next endpoint is asked.
func TestParseBatch_HangingEndpointFailsOver(t *testing.T) {
	hang, err := net.Listen("tcp", "127.0.0.1:0") // accepts, never replies
	require.NoError(t, err)
	t.Cleanup(func() { _ = hang.Close() })
	d := newFakeLLM(t)
	release, err := d.Acquire(t.Context())
	require.NoError(t, err)
	defer release()
	second := aicalltest.TextEndpoint("second", d.url(), "small")
	second.Priority = 2
	opts := aicall.Options{BatchTimeout: func() time.Duration { return time.Second }}
	h := aicalltest.New(t, opts, aicalltest.TextEndpoint("hangs", "http://"+hang.Addr().String()+"/v1", "big"), second)
	res, err := h.Layer.ParseBatch(t.Context(), oneFile)
	require.NoError(t, err)
	require.Equal(t, "Year One", res[0].Title)
}
