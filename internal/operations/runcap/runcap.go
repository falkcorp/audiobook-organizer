// file: internal/operations/runcap/runcap.go
// version: 1.0.0
// guid: 5ab67c37-186a-487a-8b52-415b3f946b6d
// last-edited: 2026-12-08

// Package runcap keeps a run-size cap (a "limit" or "max" param that an
// operator sets as a canary or a sample) at the count the operator approved
// when the run is interrupted and resumed.
//
// The hazard it closes: a capped op takes the first N items of what is still
// to do. The items an interrupted attempt already applied have left that set,
// so a plain re-run after a restart takes the NEXT N, and the operator who
// approved N gets up to 2N. A Budget counts the slots spent and checkpoints the
// count, and the resumed attempt runs with what is left of the cap.
//
// Both shells feed it the same way:
//
//   - HEAD (ResumeRestart): the registry merges the op's last checkpoint into
//     its params on resume (registry.requeueInPlace), so the count arrives as
//     the params key ParamKey. FromParams takes it out before the op decodes
//     its own params (several decode strictly and refuse unknown keys) and
//     the shell passes reporter.Checkpoint as the save function.
//   - native (ResumeContinue): the shell reads the count with FromRestore
//     over rc.Restore and passes rc.Checkpoint as the save function.
//
// A slot is spent BEFORE the item is applied and saved before Take returns, so
// a crash between the save and the write leaves the cap under-spent (an item
// the next attempt does not get), never over-spent.
//
// This is a leaf package on purpose (standard library only), like opmode, so
// any op in any layer can use it.
package runcap

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
)

// ParamKey is the params key a HEAD resume carries the spent count under. It
// is also the JSON name of Checkpoint.Applied, which is what puts it there.
const ParamKey = "run_cap_applied"

// Checkpoint is the state a Budget saves.
type Checkpoint struct {
	// Applied is how many slots of the cap the run has spent over all of its
	// attempts. Under no cap only the fact that a slot was spent is kept: the
	// value is at least 1 then, not a count.
	Applied int `json:"run_cap_applied"`
}

// ErrExhausted is Take's answer when the cap is spent.
var ErrExhausted = errors.New("run cap spent")

// FromParams takes ParamKey out of a HEAD op's params object and returns its
// value and the params without it. Params that do not carry the key come back
// unchanged byte for byte, so a strict decoder sees exactly what it always saw;
// params that do are rebuilt key by key in their own order, duplicates kept,
// so a duplicate-key check after this still sees every duplicate. Empty or
// null params, and params that are not an object, come back unchanged for the
// op's own decoder to judge.
func FromParams(raw json.RawMessage) (applied int, rest json.RawMessage, err error) {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || t[0] != '{' || !bytes.Contains(bytes.ToLower(t), []byte(`"`+ParamKey+`"`)) {
		return 0, raw, nil
	}
	dec := json.NewDecoder(bytes.NewReader(t))
	dec.UseNumber()
	if _, err := dec.Token(); err != nil { // '{'
		return 0, raw, nil
	}
	var out bytes.Buffer
	out.WriteByte('{')
	wrote := false
	found := false
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return 0, raw, nil // malformed: the op's decoder reports it
		}
		key, ok := tok.(string)
		if !ok {
			return 0, raw, nil
		}
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return 0, raw, nil
		}
		if strings.EqualFold(key, ParamKey) {
			var n int
			if err := json.Unmarshal(val, &n); err != nil {
				return 0, raw, fmt.Errorf("%s: %w", ParamKey, err)
			}
			if n < 0 {
				return 0, raw, fmt.Errorf("%s must not be negative (got %d)", ParamKey, n)
			}
			applied, found = n, true
			continue
		}
		if wrote {
			out.WriteByte(',')
		}
		kb, _ := json.Marshal(key)
		out.Write(kb)
		out.WriteByte(':')
		out.Write(val)
		wrote = true
	}
	if !found {
		return 0, raw, nil
	}
	out.WriteByte('}')
	return applied, out.Bytes(), nil
}

// FromRestore reads the spent count a native run checkpointed (rc.Restore). A
// run with no checkpoint has spent nothing.
func FromRestore(restore func(v any) (bool, error)) (int, error) {
	if restore == nil {
		return 0, nil
	}
	var cp Checkpoint
	ok, err := restore(&cp)
	if err != nil {
		return 0, fmt.Errorf("restore the run-cap checkpoint: %w", err)
	}
	if !ok || cp.Applied < 0 {
		return 0, nil
	}
	return cp.Applied, nil
}

// Resume is what a shell hands its core: what earlier attempts spent, and how
// to save more. The zero value is a first attempt that saves nothing (a dry
// run, a test).
type Resume struct {
	Applied int
	Save    func(state any) error
}

// Budget is a cap the core resolved (its default applied) together with what
// earlier attempts spent of it. It is safe for concurrent use: Take serialises
// the saves, so the saved count never goes backwards.
//
// A nil *Budget is a run with no cap that saves nothing (a dry run): every
// method answers for it, so a core need not branch on the mode.
type Budget struct {
	mu       sync.Mutex
	limit    int
	prior    int
	applied  int
	savedNow bool
	save     func(state any) error
}

// Budget returns the cap limit (<= 0: no cap) with what earlier attempts spent.
func (r Resume) Budget(limit int) *Budget {
	if limit < 0 {
		limit = 0
	}
	prior := max(r.Applied, 0)
	return &Budget{limit: limit, prior: prior, applied: prior, save: r.Save}
}

// Limit is the cap as resolved (0: none).
func (b *Budget) Limit() int {
	if b == nil {
		return 0
	}
	return b.limit
}

// Resumed reports whether an earlier attempt of this run spent any of the cap,
// i.e. this attempt continues one that applied something. A report the first
// attempt wrote is appended to, not overwritten, when this is true.
func (b *Budget) Resumed() bool { return b != nil && b.prior > 0 }

// Prior is how many slots earlier attempts spent.
func (b *Budget) Prior() int {
	if b == nil {
		return 0
	}
	return b.prior
}

// Applied is how many slots this run has spent over all attempts.
func (b *Budget) Applied() int {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.applied
}

// Remaining is what this attempt may still spend. With no cap it is 0 and
// unlimited is true; with a cap, exhausted is remaining == 0.
func (b *Budget) Remaining() (remaining int, unlimited bool) {
	if b == nil || b.limit == 0 {
		return 0, true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return max(b.limit-b.applied, 0), false
}

// Exhausted reports a cap with nothing left.
func (b *Budget) Exhausted() bool {
	n, unlimited := b.Remaining()
	return !unlimited && n == 0
}

// Take spends one slot before the item it stands for is applied, and saves the
// count. ErrExhausted means the cap is spent: do not apply the item. Any other
// error means the count could not be saved; the slot stays spent and the item
// must not be applied, because a resume could not know about it.
//
// Under no cap the count is saved only on the first Take of an attempt: there
// is nothing to subtract on resume, only the fact that this attempt applied
// something (Resumed) to hand on.
func (b *Budget) Take() error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limit > 0 && b.applied >= b.limit {
		return ErrExhausted
	}
	b.applied++
	if b.save == nil || (b.limit == 0 && b.savedNow) {
		return nil
	}
	if err := b.save(Checkpoint{Applied: b.applied}); err != nil {
		return fmt.Errorf("save the run-cap checkpoint (%d of %d spent): %w", b.applied, b.limit, err)
	}
	b.savedNow = true
	return nil
}

// Refund gives back a slot Take spent for an item that, in the end, was not
// applied, for a cap that counts only the items that were (a merge that was
// refused or failed). It saves the lowered count; a crash before that save
// leaves the slot spent, which under-spends the cap, never over-spends it.
func (b *Budget) Refund() error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.applied <= b.prior {
		return nil
	}
	b.applied--
	if b.save == nil || b.limit == 0 {
		return nil
	}
	if err := b.save(Checkpoint{Applied: b.applied}); err != nil {
		return fmt.Errorf("save the run-cap checkpoint (%d of %d spent): %w", b.applied, b.limit, err)
	}
	return nil
}

// IsExhausted reports whether err is Take's ErrExhausted. It is a method so a
// caller that takes the budget through an interface needs no import of this
// package to tell the two Take errors apart.
func (b *Budget) IsExhausted(err error) bool { return errors.Is(err, ErrExhausted) }
