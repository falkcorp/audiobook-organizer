// file: internal/testutil/previewtest/spec.go
// guid: daf0fc07-3eec-46f6-8220-a2de3d9b647e

package previewtest

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
)

// The params keys a caller can state a run's mode with. dry_run and dryRun
// are one family (both spellings of "write nothing when true"); apply and
// live each write when true.
const (
	ModeKeyDryRun      = "dry_run"
	ModeKeyDryRunCamel = "dryRun"
	ModeKeyApply       = "apply"
	ModeKeyLive        = "live"
)

// modeKeyOrder is every mode key, in the order they are reported.
var modeKeyOrder = []string{ModeKeyDryRun, ModeKeyDryRunCamel, ModeKeyApply, ModeKeyLive}

// ModeKeyFamily is the family a mode key belongs to: dryRun is dry_run's.
func ModeKeyFamily(k string) string {
	if k == ModeKeyDryRunCamel {
		return ModeKeyDryRun
	}
	return k
}

// Preview modes as a start request names them.
const (
	ModePreview = "preview"
	ModeLive    = "live"
)

// PreviewSpec declares how an op previews, next to the op's code.
//
// Params is a zero value of the struct the op's Run decodes its params into.
// Every mode key that struct decodes (a bool or *bool field whose JSON name is
// dry_run, dryRun, apply or live) is part of the run's mode: a preview writes
// each at its non-writing value (dry_run=true, dryRun=true, apply=false,
// live=false) and a live run each at its writing value. There is no separate
// "which key" field to get wrong: the mode keys are read off the type, so a
// declaration cannot name a key the op does not decode, and an op that gates
// on two keys (apply && !dry_run) gets both written. Whether the declared type
// really is the one Run decodes is checked by behavioural tests that run the
// op with previewtest.Resolve's output (see TestPreviewBehaviour_* in the op packages);
// the type system does not tie the two.
//
// LiveOneOf names write switches of which a live run must set exactly one
// itself, for an op with several kinds of write (itunes.clone-into-library:
// apply, rollback, repair). A preview writes them all false; a live run
// refuses unless the caller set exactly one true, because no default choice
// between them is safe. They are not mode keys, and a key may not be both.
//
// StartCheck, when set, refuses params that cannot do what the mode asks
// (a live run whose params select a report-only mode, a key the preview
// value makes fail at run time). It sees the params Resolve is about to
// return; an error refuses the start.
//
// AnyFamilyWrites declares how an op with two mode-key families (dry_run and
// apply, say) combines them at run time. False, the default, is "writes only
// when every family says write" (repoint-version-primary: apply && !dry_run);
// true is "writes when any family says write" (version-group-primary-repair:
// apply || dry_run==false). Resolve writes every key either way, so it only
// changes how SameMode reads a body the caller wrote. Check refuses it on an
// op with fewer than two families.
//
// The zero value means the op has no preview a caller can ask for by params:
// it ignores every mode key, or previews only through a different op or
// handler. /api/v3/ops then requires an explicit mode "live" to start it and
// passes params through untouched.
type PreviewSpec struct {
	Params          any
	LiveOneOf       []string
	StartCheck      func(params map[string]json.RawMessage, live bool) error
	AnyFamilyWrites bool
}

// IsZero reports whether no preview is declared.
func (p PreviewSpec) IsZero() bool {
	return p.Params == nil && len(p.LiveOneOf) == 0 && p.StartCheck == nil && !p.AnyFamilyWrites
}

// Check returns why the declaration is unusable, nil when it is usable or
// when nothing is declared. ValidateOpDef refuses to register an op whose
// declaration does not check.
func (p PreviewSpec) Check() error {
	if p.IsZero() {
		return nil
	}
	if p.Params == nil {
		return fmt.Errorf("preview declared without the params type the op decodes")
	}
	fields, err := paramsFields(p.Params)
	if err != nil {
		return err
	}
	switches := append(slices.Clone(modeKeyOrder), p.LiveOneOf...)
	for name := range fields {
		for _, k := range switches {
			if name != k && strings.EqualFold(name, k) {
				return fmt.Errorf("preview params %s field %q differs from mode key %q only in case; tag it exactly %q",
					paramsTypeName(p.Params), name, k, k)
			}
		}
	}
	seen := map[string]bool{}
	for _, k := range p.LiveOneOf {
		if seen[k] {
			return fmt.Errorf("preview LiveOneOf lists %q twice", k)
		}
		seen[k] = true
		if ModeKeyFamily(k) == ModeKeyDryRun {
			return fmt.Errorf("preview LiveOneOf lists %q, which writes when false; only write switches belong there", k)
		}
		if err := boolField(fields, k, p.Params); err != nil {
			return fmt.Errorf("preview LiveOneOf: %w", err)
		}
	}
	keys := p.ModeKeys()
	for _, k := range keys {
		if err := boolField(fields, k, p.Params); err != nil {
			return err
		}
	}
	if len(keys) == 0 && len(p.LiveOneOf) == 0 {
		return fmt.Errorf("preview params %s decodes none of %v and declares no LiveOneOf", paramsTypeName(p.Params), modeKeyOrder)
	}
	if p.AnyFamilyWrites && len(p.ModeFamilies()) < 2 {
		return fmt.Errorf("preview AnyFamilyWrites set on %s, which decodes mode keys of fewer than two families %v",
			paramsTypeName(p.Params), keys)
	}
	return nil
}

// ModeKeys returns the mode keys the declared params type decodes, in report
// order, leaving out LiveOneOf switches. Nil when nothing is declared.
func (p PreviewSpec) ModeKeys() []string {
	if p.Params == nil {
		return nil
	}
	fields, err := paramsFields(p.Params)
	if err != nil {
		return nil
	}
	var out []string
	for _, k := range modeKeyOrder {
		if _, ok := fields[k]; ok && !slices.Contains(p.LiveOneOf, k) {
			out = append(out, k)
		}
	}
	return out
}

// ModeFamilies returns the distinct families of ModeKeys: an op whose type
// decodes both dry_run and apply has two. How a run combines them is
// AnyFamilyWrites.
func (p PreviewSpec) ModeFamilies() []string {
	var out []string
	for _, k := range p.ModeKeys() {
		if f := ModeKeyFamily(k); !slices.Contains(out, f) {
			out = append(out, f)
		}
	}
	return out
}

// ModeError is a start request whose params and mode cannot be reconciled.
// Every one is the caller's to fix (an HTTP 400).
type ModeError struct{ Msg string }

func (e *ModeError) Error() string { return e.Msg }

func modeErrorf(format string, args ...any) error {
	return &ModeError{Msg: fmt.Sprintf(format, args...)}
}

func paramsTypeName(params any) string {
	t := reflect.TypeOf(params)
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t.String()
}

// paramsFields maps every JSON name the params struct decodes (exact tag
// names, embedded structs flattened the way encoding/json flattens them) to
// the field's type.
func paramsFields(params any) (map[string]reflect.Type, error) {
	t := reflect.TypeOf(params)
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return nil, fmt.Errorf("preview params %s is not a struct", t)
	}
	out := map[string]reflect.Type{}
	collectJSONFields(t, out, 0)
	return out, nil
}

func collectJSONFields(t reflect.Type, out map[string]reflect.Type, depth int) {
	if depth > 8 {
		return
	}
	var embedded []reflect.Type
	for f := range t.Fields() {
		tag, hasTag := f.Tag.Lookup("json")
		tagName, _, _ := strings.Cut(tag, ",")
		if tagName == "-" {
			continue
		}
		if f.Anonymous && tagName == "" {
			et := f.Type
			for et.Kind() == reflect.Pointer {
				et = et.Elem()
			}
			if et.Kind() == reflect.Struct {
				embedded = append(embedded, et)
				continue
			}
		}
		if !f.IsExported() {
			continue
		}
		key := tagName
		if !hasTag || key == "" {
			key = f.Name
		}
		if _, dup := out[key]; !dup {
			out[key] = f.Type
		}
	}
	// A field of the outer struct shadows an embedded one of the same name,
	// as in encoding/json.
	for _, et := range embedded {
		collectJSONFields(et, out, depth+1)
	}
}

func boolField(fields map[string]reflect.Type, k string, params any) error {
	ft, ok := fields[k]
	if !ok {
		return fmt.Errorf("preview params %s has no field tagged %q", paramsTypeName(params), k)
	}
	for ft.Kind() == reflect.Pointer {
		ft = ft.Elem()
	}
	if ft.Kind() != reflect.Bool {
		return fmt.Errorf("preview params %s field %q is %s, not bool", paramsTypeName(params), k, ft)
	}
	return nil
}
