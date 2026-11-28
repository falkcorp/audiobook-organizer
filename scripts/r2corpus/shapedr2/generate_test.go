// file: scripts/r2corpus/shapedr2/generate_test.go
// version: 0.1.0
// guid: c8f31a56-0e92-4d7b-a4c3-6b15e9d02f78
// last-edited: 2026-11-28

//go:build r2corpus_shaped_r2

package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The row writer's own rules, which the job's cell cannot reach from internal/books
// (this is a main package): only the one named free-text field of a family grows,
// a store that holds the generator's own output is refused, and the generated IDs
// never collide with a fixture ID's shape.

func TestPad_OnlyTheNamedFieldGrows(t *testing.T) {
	raw := []byte(`{"id":1794310390546953248,"token_hash":"` + strings.Repeat("a", 64) + `","timestamp":"2026-11-10T11:33:10.752477143Z","summary":"started","tags":["x"],"level":"info"}`)
	tpl := compile(raw, nil, "summary")
	require.True(t, tpl.sized, "the named string field is the pad point")

	for _, want := range []int{len(raw) + 500, len(raw) - 3, len(raw)} {
		got := tpl.build(nil, nil, want)
		require.True(t, json.Valid(got), "%d: %s", want, got)
		var before, after map[string]any
		require.NoError(t, json.Unmarshal(raw, &before))
		require.NoError(t, json.Unmarshal(got, &after))
		for k, v := range before {
			if k == "summary" {
				continue
			}
			assert.Equal(t, v, after[k], "field %q changed when the value was resized to %d", k, want)
		}
		assert.Len(t, after["token_hash"], 64, "a hash must stay a 64-character SHA-256")
	}
	assert.Equal(t, len(raw)+500, len(tpl.build(nil, nil, len(raw)+500)))
}

func TestPad_TypedFieldsAreNeverPadPoints(t *testing.T) {
	raw := []byte(`{"id":7,"token_hash":"` + strings.Repeat("b", 64) + `","summary":"s","nested":{"summary":"inner"},"n":null}`)
	for _, name := range []string{"id", "n", "missing", "nested.summary"} {
		tpl := compile(raw, nil, name)
		assert.Falsef(t, tpl.sized, "%q has no top-level string value and must not pad", name)
		assert.Equal(t, string(raw), string(tpl.build(nil, nil, len(raw)+100)), "%q: an unpadded template builds the row as it was", name)
	}
	// The named field of a NESTED object is not the top-level one.
	tpl := compile(raw, nil, "summary")
	got := tpl.build(nil, nil, len(raw)+40)
	var doc struct {
		Summary string `json:"summary"`
		Nested  struct {
			Summary string `json:"summary"`
		} `json:"nested"`
	}
	require.NoError(t, json.Unmarshal(got, &doc))
	assert.Equal(t, "inner", doc.Nested.Summary)
	assert.Greater(t, len(doc.Summary), 1)
}

func TestNamespace_GeneratedIDsAreRecognisedAndFixtureIDsAreNot(t *testing.T) {
	for role := 0; role < nRoles; role++ {
		for _, n := range []int64{0, 1, 584, 43_745_789, 1<<40 - 1} {
			id := ulid(1794310390546, role, n)
			assert.Truef(t, isGeneratedID(id), "ulid(role %d, n %d) = %s is not recognised", role, n, id)
		}
	}
	// A fixture ID: random bits in the tail.
	for _, id := range []string{"01M72KQH0F5807X9C134F6NXN8", "01M731PC0SK43T7036V3AHDJB4", "01M72KQHXM3TJDMDBTC8G90416"} {
		assert.Falsef(t, isGeneratedID(id), "%s looks generated", id)
	}
	assert.False(t, isGeneratedID("short"))
	assert.False(t, isGeneratedID(strings.Repeat("U", 26)), "U is not a Crockford digit")
}

func TestNamespace_ASourceHoldingGeneratedIDsIsRefused(t *testing.T) {
	gen := ulid(1794310390546, rOp, 3)
	s := &seedUnits{ops: []*unit{{id: gen, slots: []slot{{lit: gen, kind: kRole, role: rOp}}}}}
	err := s.checkNamespace()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already holds")
	assert.Contains(t, err.Error(), gen)

	clean := &seedUnits{ops: []*unit{{id: "x", slots: []slot{{lit: "01M72KQH0F5807X9C134F6NXN8", kind: kRole, role: rOp}}}}}
	assert.NoError(t, clean.checkNamespace())
}

func TestPad_NeverCutsIntoASlotValue(t *testing.T) {
	// The named field's content starts with a slot: shrinking the value must stop
	// at the segment boundary and leave the clone's own ID whole.
	id := "01M72KQH0F5807X9C134F6NXN8"
	raw := []byte(`{"id":"x","summary":"` + id + ` tail"}`)
	tpl := compile(raw, []slot{{lit: id, kind: kRole, role: rOp}}, "summary")
	require.True(t, tpl.sized)
	vals := []string{ulid(1794310390546, rOp, 7)} // indexed by slot
	got := tpl.build(nil, vals, 10) // far below the template's own size
	require.True(t, json.Valid(got), "%s", got)
	assert.Contains(t, string(got), vals[0])
}
