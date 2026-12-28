// file: internal/books/taskstart/taskstart.go
// guid: 931626be-7831-4239-9d98-dbd3df9a753a

// Package taskstart starts a books task kind on core through the module's task
// client: the one path a handler or a background caller starts a job by.
package taskstart

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/falkcorp/mediacore/tasks"
)

var (
	// ErrNoClient: the module's task client is not bound, or not up yet.
	ErrNoClient = errors.New("the task client is not available")
	// ErrModeKey: the params carry a run-mode key. The mode is Request.Preview.
	ErrModeKey = errors.New("params carry the run mode")
)

// Request is one start.
type Request struct {
	Kind tasks.Kind
	// Params is the kind's params, encoded as JSON; a json.RawMessage is sent as
	// it is and nil sends none.
	Params any
	// Preview starts a dry run. The zero value is a live run.
	Preview bool
	// PlanRef is the preview run whose plan a live run applies.
	PlanRef tasks.RunID
	// Route names the kind's RouteStarts arm when this start serves that route
	// (books' routeArms): core then judges the request's person on the route's
	// own gate instead of the kind's Start requirement. A route that has an arm
	// and does not name it answers 403 to people the route admits.
	Route string
}

// Starter starts kinds through the module's task client.
type Starter struct{ client func() tasks.Client }

// New returns a Starter. client may be nil, or return nil until the kernel has
// bound the client; a start then fails with ErrNoClient.
func New(client func() tasks.Client) Starter { return Starter{client: client} }

// Start starts the run and returns its id. The id is empty when core held the
// start to join a later run (a Debounce kind).
//
// Core stamps the actor: the person whose request ctx belongs to, or the books
// system actor for a call made outside a request. That actor may start only the
// kinds core admits it to.
func (s Starter) Start(ctx context.Context, r Request) (string, error) {
	params, err := encodeParams(r.Params)
	if err != nil {
		return "", fmt.Errorf("start %s: %w", r.Kind, err)
	}
	var c tasks.Client
	if s.client != nil {
		c = s.client()
	}
	if c == nil {
		return "", fmt.Errorf("start %s: %w", r.Kind, ErrNoClient)
	}
	mode := tasks.ModeRequestLive
	if r.Preview {
		mode = tasks.ModeRequestPreview
	}
	ref, err := c.Start(ctx, r.Kind, tasks.StartRequest{
		Mode:    mode,
		Params:  params,
		PlanRef: r.PlanRef,
		Trigger: tasks.TriggerManual,
		Route:   r.Route,
	})
	if err != nil {
		return "", fmt.Errorf("start %s: %w", r.Kind, err)
	}
	return string(ref.ID), nil
}

// encodeParams is v as JSON. It refuses a mode key: every kind's decoder
// refuses one too, and a caller that sends dry_run as a param would otherwise
// learn it only from the failed run.
func encodeParams(v any) (json.RawMessage, error) {
	if v == nil {
		return nil, nil
	}
	raw, ok := v.(json.RawMessage)
	if !ok {
		var err error
		if raw, err = json.Marshal(v); err != nil {
			return nil, fmt.Errorf("encode params: %w", err)
		}
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) == nil {
		for k := range obj {
			if IsModeKey(k) {
				return nil, fmt.Errorf("%w: %q", ErrModeKey, k)
			}
		}
	}
	return raw, nil
}

// IsModeKey reports whether k is a params key HEAD's jobs read the run's mode
// from. The match ignores case, as encoding/json does.
func IsModeKey(k string) bool {
	return strings.EqualFold(k, "dry_run") || strings.EqualFold(k, "dryRun") || strings.EqualFold(k, "apply")
}
