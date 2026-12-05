// file: internal/operations/registry/param_keys_test.go
// version: 1.0.0
// guid: d3a7b1f8-5e20-4c69-9a4b-27f0c8e51d63
// last-edited: 2026-12-04

package registry

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// The params a security review sent: two keys one decoder cannot tell apart.
// Each of them reads one way as sent (the later key wins) and the other way
// once a map has sorted the object, so each is refused.
func TestCheckKeyCollisions_RefusesTheReviewersProbes(t *testing.T) {
	for _, tc := range []struct{ name, params string }{
		{"kind spelled twice", `{"kind":"apply-candidate","KIND":"write-back","book_id":"b1"}`},
		{"rename spelled twice", `{"kind":"write-back","rename":true,"RENAME":false}`},
		{"batch apply rename", `{"book_ids":["b1"],"rename":true,"RENAME":false}`},
		{"identical keys", `{"rename":true,"rename":false}`},
		{"mixed case", `{"Rename":true,"rEnAmE":false}`},
		{"nested object", `{"pins":{"b1":{"hash":"x","Hash":"y"}}}`},
		// A map keyed by ids is refused too when two ids differ only in case:
		// the keys are as ambiguous to a struct-less reader as a field's are.
		{"id-keyed map", `{"pins":{"b1":{"hash":"x"},"B1":{"hash":"y"}}}`},
		{"object in an array", `{"items":[{"a":1},{"b":1,"B":2}]}`},
		{"kelvin sign is k", "{\"kind\":1,\"Kind\":2}"},
		{"long s is s", "{\"stats\":1,\"ſtats\":2}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckKeyCollisions([]byte(tc.params))
			var ke *KeyCollisionError
			if !errors.As(err, &ke) {
				t.Fatalf("CheckKeyCollisions(%s) = %v, want a *KeyCollisionError", tc.params, err)
			}
			if ke.Path == "" || ke.A == "" || ke.B == "" || !strings.Contains(ke.Error(), ke.Path) {
				t.Errorf("error does not say where: %+v: %s", ke, ke.Error())
			}
		})
	}
}

// The same keys are not a collision once they differ by more than case, and
// params with no keys at all are not the check's to refuse.
func TestCheckKeyCollisions_AcceptsDistinctKeys(t *testing.T) {
	for _, params := range []string{
		``, `   `, `null`, `{}`, `[]`, `"rename"`, `7`, `not json`,
		`{"rename":true,"renamed":false,"kind":"x"}`,
		`{"a":{"x":1},"b":{"X":1}}`,
		`{"items":[{"a":1},{"A":1}]}`,
		`{"book_ids":["b1","B1"],"rename":false}`,
		`{"pins":{"b1":{"hash":"x"},"b2":{"hash":"y"}}}`,
	} {
		if err := CheckKeyCollisions([]byte(params)); err != nil {
			t.Errorf("CheckKeyCollisions(%q) = %v, want nil", params, err)
		}
	}
}

func TestCheckKeyCollisions_RefusesNestingPastTheBound(t *testing.T) {
	deep := strings.Repeat(`{"a":`, maxKeyCheckDepth+2) + `1` + strings.Repeat(`}`, maxKeyCheckDepth+2)
	if err := CheckKeyCollisions([]byte(deep)); err == nil {
		t.Fatal("params nested past the bound were accepted")
	}
	ok := strings.Repeat(`{"a":`, 20) + `1` + strings.Repeat(`}`, 20)
	if err := CheckKeyCollisions([]byte(ok)); err != nil {
		t.Fatalf("modest nesting refused: %v", err)
	}
}

// The reviewer's premise, pinned: a case-variant pair decodes to the later key
// as sent, and to the other one after the map round trip every resume and
// every v3 mode resolution does. If this ever stops being true the refusal is
// unnecessary; while it holds, the refusal is what keeps the gate and the run
// reading the same bytes.
func TestKeyCollisions_ReadDifferentlyAfterAMapRoundTrip(t *testing.T) {
	type p struct {
		Rename *bool `json:"rename"`
	}
	read := func(raw []byte) bool {
		var v p
		if err := json.Unmarshal(raw, &v); err != nil || v.Rename == nil {
			t.Fatalf("decode %s: %v", raw, err)
		}
		return *v.Rename
	}
	sent := []byte(`{"rename":true,"RENAME":false}`)
	var m map[string]json.RawMessage
	if err := json.Unmarshal(sent, &m); err != nil {
		t.Fatal(err)
	}
	resorted, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if read(sent) == read(resorted) {
		t.Fatalf("%s and %s read the same; the premise of the refusal changed", sent, resorted)
	}
	if CheckKeyCollisions(sent) == nil {
		t.Fatal("the pair that reads two ways was not refused")
	}
}

// A checkpoint's keys replace the params' however the two spell them, so a
// base key spelled in another case cannot sit beside the overlay's and turn
// the merged object into a pair that decodes by sort order.
func TestMergeJSONParams_OverlayReplacesACaseVariantBaseKey(t *testing.T) {
	merged, err := mergeJSONParams([]byte(`{"RENAME":false,"book_ids":["b1","b2"]}`), []byte(`{"rename":true,"book_ids":["b2"]}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckKeyCollisions(merged); err != nil {
		t.Fatalf("merge produced colliding keys: %v: %s", err, merged)
	}
	var got struct {
		Rename  *bool    `json:"rename"`
		BookIDs []string `json:"book_ids"`
	}
	if err := json.Unmarshal(merged, &got); err != nil {
		t.Fatal(err)
	}
	if got.Rename == nil || !*got.Rename || len(got.BookIDs) != 1 || got.BookIDs[0] != "b2" {
		t.Errorf("merged = %s", merged)
	}
}
