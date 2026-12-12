// file: core/internal/jsonschemax/text_types_test.go
// guid: 9a4c2e61-3b7f-4d18-8e05-c1f6b2d7a943

package jsonschemax

import (
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// shade is an int enum with a text form, as library.Role is: encoding/json
// writes it as a string.
type shade int

func (s shade) MarshalText() ([]byte, error) { return []byte([]string{"dark", "knight"}[s]), nil }
func (s *shade) UnmarshalText(b []byte) error {
	switch string(b) {
	case "dark":
		*s = 0
	case "knight":
		*s = 1
	default:
		return errors.New("bad shade")
	}
	return nil
}

// cowl has a text form only through its pointer, which encoding/json uses only
// for an addressable value: its shape depends on the caller, so it is left to
// jsonschema-go (an object).
type cowl struct{ _ int }

func (c *cowl) MarshalText() ([]byte, error) { return []byte("cowl"), nil }

// both is a json.Marshaler too: encoding/json uses MarshalJSON, so its shape is
// unknown here and it is left to jsonschema-go.
type both int

func (both) MarshalText() ([]byte, error) { return []byte("x"), nil }
func (both) MarshalJSON() ([]byte, error) { return []byte(`{"x":1}`), nil }

type suit struct {
	Shade   shade            `json:"shade"`
	Shades  []shade          `json:"shades"`
	ByName  map[string]shade `json:"by_name"`
	Cowl    cowl             `json:"cowl"`
	Ptr     *shade           `json:"ptr,omitempty"`
	Both    both             `json:"both"`
	Plain   int              `json:"plain"`
	Floor   int64            `json:"floor" schema:"required=false,minimum=-1"`
	Pattern string           `json:"pattern" schema:"pattern=^required=false$"`
}

// TestFor_TextMarshalersAreStrings: a type encoding/json writes through
// a value MarshalText reflects as a string wherever it appears, and its JSON
// form validates; an override still wins; a json.Marshaler and a pointer-only
// MarshalText are left alone.
func TestFor_TextMarshalersAreStrings(t *testing.T) {
	s, err := For[suit](nil)
	if err != nil {
		t.Fatal(err)
	}
	p := s.Properties
	for name, got := range map[string]string{
		"shade":   p["shade"].Type,
		"shades":  p["shades"].Items.Type,
		"by_name": p["by_name"].AdditionalProperties.Type,
		"cowl":    p["cowl"].Type,
		"plain":   p["plain"].Type,
	} {
		want := "string"
		switch name {
		case "plain":
			want = "integer"
		case "cowl":
			want = "object"
		}
		if got != want {
			t.Errorf("%s: type %q, want %q", name, got, want)
		}
	}
	if p["both"].Type == "string" {
		t.Error("a json.Marshaler was rendered as a string")
	}
	r, err := s.Resolve(nil)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(suit{Shade: 1, Shades: []shade{0, 1}, ByName: map[string]shade{"b": 1}, Pattern: "required=false"})
	if err != nil {
		t.Fatal(err)
	}
	var inst any
	if err := json.Unmarshal(b, &inst); err != nil {
		t.Fatal(err)
	}
	if err := r.Validate(inst); err != nil && !strings.Contains(err.Error(), "both") {
		t.Errorf("a marshalled value fails its own schema: %v", err)
	}
	// An override the caller names is kept.
	o := Overrides{reflect.TypeFor[shade](): {Type: "string", Enum: []any{"dark", "knight"}}}
	s2, err := For[suit](o)
	if err != nil {
		t.Fatal(err)
	}
	if len(s2.Properties["shade"].Enum) != 2 {
		t.Errorf("the caller's override was replaced: %+v", s2.Properties["shade"])
	}
	if len(o) != 1 {
		t.Errorf("For modified the caller's table: %v", o)
	}
}

// TestFor_RequiredFalse: schema:"required=false" takes a field out of its
// struct's required list (and composes with other keywords); a pattern whose
// text reads like it does not; any other value is refused.
func TestFor_RequiredFalse(t *testing.T) {
	s, err := For[suit](nil)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(s.Required, "floor") {
		t.Errorf("required = %v, want floor left out", s.Required)
	}
	if !slices.Contains(s.Required, "pattern") || !slices.Contains(s.Required, "plain") {
		t.Errorf("required = %v, want pattern and plain kept", s.Required)
	}
	if m := s.Properties["floor"].Minimum; m == nil || *m != -1 {
		t.Errorf("floor minimum = %v, want -1", m)
	}
	type bad struct {
		X int `json:"x" schema:"required=true"`
	}
	if _, err := For[bad](nil); err == nil || !strings.Contains(err.Error(), `only "false"`) {
		t.Errorf("required=true = %v, want a refusal", err)
	}
}
