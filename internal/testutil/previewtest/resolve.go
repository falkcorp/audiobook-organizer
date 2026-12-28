// file: internal/testutil/previewtest/resolve.go
// guid: c3c30fa8-0675-4498-b916-b9529bf071ba

// Package previewtest writes an op's mode keys into its params the way a start
// in a mode did under HEAD's generic start routes, so the behavioural tests can
// run an op in each mode its Preview declares.
package previewtest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

// modeKeyOrder is every mode key, in the order they are reported.
var modeKeyOrder = []string{registry.ModeKeyDryRun, registry.ModeKeyDryRunCamel, registry.ModeKeyApply, registry.ModeKeyLive}

// modeKeyWritesWhenTrue: apply and live write when true, dry_run and dryRun
// when false.
func modeKeyWritesWhenTrue(k string) bool {
	return k == registry.ModeKeyApply || k == registry.ModeKeyLive
}

func modeErrorf(format string, args ...any) error {
	return &registry.ModeError{Msg: fmt.Sprintf(format, args...)}
}

// Resolve applies mode ("", "preview" or "live") to params, a JSON object,
// and returns the params to queue.
//
//   - A mode key or LiveOneOf switch spelled in a different case is refused:
//     encoding/json would decode it into the same field, so {"APPLY":true}
//     would reach an op whose mode was resolved without it.
//   - A mode key the declared type does not decode is refused: the op would
//     never see it.
//   - Each stated mode key and true LiveOneOf switch implies a mode; keys
//     that imply different modes are refused.
//   - An empty mode takes the stated keys' mode, else preview. A mode that
//     contradicts a stated key is refused.
//   - Every mode key is then written at the mode's value, LiveOneOf switches
//     are written false for a preview, and a live run with LiveOneOf must
//     have exactly one switch true.
//   - StartCheck, when declared, sees the result last.
//
// Every error is a *registry.ModeError.
func Resolve(p registry.PreviewSpec, params json.RawMessage, mode string) (json.RawMessage, error) {
	if p.IsZero() {
		return nil, modeErrorf("no preview declared")
	}
	if err := p.Check(); err != nil {
		return nil, modeErrorf("preview declaration is unusable: %v", err)
	}
	switch mode {
	case "", registry.ModePreview, registry.ModeLive:
	default:
		return nil, modeErrorf(`mode must be %q or %q`, registry.ModePreview, registry.ModeLive)
	}
	m, err := paramsObject(params)
	if err != nil {
		return nil, err
	}
	if err := refuseCaseVariants(m, p.LiveOneOf); err != nil {
		return nil, err
	}
	keys := p.ModeKeys()
	for _, k := range modeKeyOrder {
		if _, ok := m[k]; ok && !slices.Contains(keys, k) {
			if slices.Contains(p.LiveOneOf, k) {
				continue
			}
			return nil, modeErrorf("this op does not read %s; its mode keys are %v", k, keys)
		}
	}

	stated, statedBy := "", ""
	imply := func(k, md string) error {
		if stated != "" && stated != md {
			return modeErrorf("%s and %s in params disagree about the mode", statedBy, k)
		}
		stated, statedBy = md, k
		return nil
	}
	for _, k := range keys {
		raw, ok := m[k]
		if !ok {
			continue
		}
		v, err := paramsBool(raw, k)
		if err != nil {
			return nil, err
		}
		md := registry.ModePreview
		if v == modeKeyWritesWhenTrue(k) {
			md = registry.ModeLive
		}
		if err := imply(k, md); err != nil {
			return nil, err
		}
	}
	var on []string
	for _, k := range p.LiveOneOf {
		raw, ok := m[k]
		if !ok {
			continue
		}
		v, err := paramsBool(raw, k)
		if err != nil {
			return nil, err
		}
		if v {
			on = append(on, k)
			if err := imply(k, registry.ModeLive); err != nil {
				return nil, err
			}
		}
	}

	if mode == "" {
		mode = registry.ModePreview
		if stated != "" {
			mode = stated
		}
	} else if stated != "" && stated != mode {
		return nil, modeErrorf("mode %s contradicts %s in params", mode, statedBy)
	}
	live := mode == registry.ModeLive
	for _, k := range keys {
		m[k] = jsonBool(live == modeKeyWritesWhenTrue(k))
	}
	if len(p.LiveOneOf) > 0 {
		if live {
			if len(on) != 1 {
				return nil, modeErrorf("a live run of this op must set exactly one of %v to true in params; got %v", p.LiveOneOf, on)
			}
		} else {
			for _, k := range p.LiveOneOf {
				m[k] = jsonBool(false)
			}
		}
	}
	if p.StartCheck != nil {
		if err := p.StartCheck(m, live); err != nil {
			return nil, &registry.ModeError{Msg: err.Error()}
		}
	}
	out, merr := json.Marshal(m)
	if merr != nil {
		return nil, modeErrorf("params: %v", merr)
	}
	return out, nil
}

func refuseCaseVariants(m map[string]json.RawMessage, extra []string) error {
	switches := append(slices.Clone(modeKeyOrder), extra...)
	for name := range m {
		for _, k := range switches {
			if name != k && strings.EqualFold(name, k) {
				return modeErrorf("params key %q differs from %q only in case; send %q", name, k, k)
			}
		}
	}
	return nil
}

func paramsObject(params json.RawMessage) (map[string]json.RawMessage, error) {
	t := bytes.TrimSpace(params)
	if len(t) == 0 {
		return map[string]json.RawMessage{}, nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(t, &m); err != nil || m == nil {
		return nil, modeErrorf("params must be a JSON object")
	}
	return m, nil
}

func paramsBool(raw json.RawMessage, k string) (bool, error) {
	var v bool
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, &v) != nil {
		return false, modeErrorf("%s must be true or false", k)
	}
	return v, nil
}

func jsonBool(v bool) json.RawMessage {
	if v {
		return json.RawMessage("true")
	}
	return json.RawMessage("false")
}
