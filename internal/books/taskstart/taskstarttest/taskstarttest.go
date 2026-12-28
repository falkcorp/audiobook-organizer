// file: internal/books/taskstart/taskstarttest/taskstarttest.go
// guid: cf13174f-8042-4a5c-a088-b38fe4569e9c

// Package taskstarttest is a recording task client for tests of code that
// starts jobs.
package taskstarttest

import (
	"context"
	"sync"

	"github.com/falkcorp/mediacore/tasks"
)

// Started is one recorded start. Ctx is the caller's context, which is what
// core stamps the run's actor from.
type Started struct {
	Ctx  context.Context
	Kind tasks.Kind
	Req  tasks.StartRequest
}

// String is the start in one line for an assertion: the kind, the mode, the
// params, and what else the request names.
func (s Started) String() string {
	mode := "unset"
	switch s.Req.Mode {
	case tasks.ModeRequestLive:
		mode = "live"
	case tasks.ModeRequestPreview:
		mode = "preview"
	}
	out := string(s.Kind) + " " + mode
	if s.Req.Params != nil {
		out += " " + string(s.Req.Params)
	}
	if s.Req.PlanRef != "" {
		out += " plan=" + string(s.Req.PlanRef)
	}
	if s.Req.Route != "" {
		out += " route=" + s.Req.Route
	}
	return out
}

// Client records every Start and answers it with Ref and Err. Any other
// method panics.
type Client struct {
	tasks.Client
	Ref tasks.RunRef
	Err error

	mu     sync.Mutex
	starts []Started
}

// Start records the call.
func (c *Client) Start(ctx context.Context, kind tasks.Kind, req tasks.StartRequest) (tasks.RunRef, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.starts = append(c.starts, Started{Ctx: ctx, Kind: kind, Req: req})
	return c.Ref, c.Err
}

// Provider is the client in the form taskstart.New takes.
func (c *Client) Provider() func() tasks.Client { return func() tasks.Client { return c } }

// Starts is every recorded start, oldest first.
func (c *Client) Starts() []Started {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Started(nil), c.starts...)
}

// Lines is every recorded start as a String, oldest first; nil for none.
func (c *Client) Lines() []string {
	var out []string
	for _, s := range c.Starts() {
		out = append(out, s.String())
	}
	return out
}
