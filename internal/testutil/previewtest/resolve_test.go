// file: internal/testutil/previewtest/resolve_test.go
// guid: ccc0b2bd-abba-4412-9c0d-e9914b8fd990

package previewtest

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

type previewDryRunParams struct {
	DryRun      *bool `json:"dry_run,omitempty"`
	DryRunCamel *bool `json:"dryRun,omitempty"`
	Limit       int   `json:"limit"`
}

type previewSnakeOnly struct {
	DryRun *bool `json:"dry_run,omitempty"`
}

type previewApplyParams struct {
	Apply bool `json:"apply"`
}

type previewLiveParams struct {
	Live bool `json:"live"`
}

// previewTwoFamilies is the vg-primary-repair / repoint-version-primary shape:
// a write needs apply && !dry_run.
type previewTwoFamilies struct {
	Apply  bool `json:"apply"`
	DryRun bool `json:"dry_run"`
}

type previewStringApply struct {
	Apply string `json:"apply"`
}

type previewEmbedded struct {
	previewDryRunParams
	Other string `json:"other"`
}

type previewUntagged struct {
	DryRun bool
}

type previewCaseVariant struct {
	Apply bool `json:"APPLY"`
}

type previewNoModeKey struct {
	Limit int `json:"limit"`
}

type previewOneOf struct {
	Apply    bool     `json:"apply"`
	Rollback bool     `json:"rollback"`
	Repair   bool     `json:"repair"`
	GroupIDs []string `json:"group_ids"`
}

func TestPreviewSpec_ResolveWritesEveryModeKey(t *testing.T) {
	cases := []struct {
		name   string
		spec   registry.PreviewSpec
		params string
		mode   string
		want   map[string]any
	}{
		{"dry_run preview", registry.PreviewSpec{Params: previewSnakeOnly{}}, `{}`, "preview", map[string]any{"dry_run": true}},
		{"dry_run live", registry.PreviewSpec{Params: previewSnakeOnly{}}, `{}`, "live", map[string]any{"dry_run": false}},
		{"both spellings written", registry.PreviewSpec{Params: previewDryRunParams{}}, `{"limit":3}`, "live",
			map[string]any{"dry_run": false, "dryRun": false, "limit": float64(3)}},
		{"apply preview", registry.PreviewSpec{Params: previewApplyParams{}}, `{}`, "preview", map[string]any{"apply": false}},
		{"live live", registry.PreviewSpec{Params: previewLiveParams{}}, `{}`, "live", map[string]any{"live": true}},
		{"two families preview", registry.PreviewSpec{Params: previewTwoFamilies{}}, `{}`, "preview", map[string]any{"apply": false, "dry_run": true}},
		{"two families live", registry.PreviewSpec{Params: previewTwoFamilies{}}, `{}`, "live", map[string]any{"apply": true, "dry_run": false}},
		{"omitted mode, no keys, is a preview", registry.PreviewSpec{Params: previewTwoFamilies{}}, `{}`, "", map[string]any{"apply": false, "dry_run": true}},
		{"omitted mode follows a stated key", registry.PreviewSpec{Params: previewTwoFamilies{}}, `{"apply":true}`, "", map[string]any{"apply": true, "dry_run": false}},
		{"omitted mode follows stated keys that agree", registry.PreviewSpec{Params: previewTwoFamilies{}}, `{"apply":true,"dry_run":false}`, "", map[string]any{"apply": true, "dry_run": false}},
		{"LiveOneOf preview writes all false", registry.PreviewSpec{Params: previewOneOf{}, LiveOneOf: []string{"apply", "rollback", "repair"}}, `{"group_ids":["g"]}`, "preview",
			map[string]any{"apply": false, "rollback": false, "repair": false, "group_ids": []any{"g"}}},
		{"LiveOneOf live keeps the caller's one switch", registry.PreviewSpec{Params: previewOneOf{}, LiveOneOf: []string{"apply", "rollback", "repair"}}, `{"rollback":true}`, "live",
			map[string]any{"rollback": true}},
		{"LiveOneOf omitted mode follows a true switch", registry.PreviewSpec{Params: previewOneOf{}, LiveOneOf: []string{"apply", "rollback", "repair"}}, `{"repair":true}`, "",
			map[string]any{"repair": true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := Resolve(tc.spec, json.RawMessage(tc.params), tc.mode)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if got := decodeMap(t, out); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("Resolve(%s, %q) = %v, want %v", tc.params, tc.mode, got, tc.want)
			}
		})
	}
}

func TestPreviewSpec_ResolveRefuses(t *testing.T) {
	oneOf := registry.PreviewSpec{Params: previewOneOf{}, LiveOneOf: []string{"apply", "rollback", "repair"}}
	cases := []struct {
		name    string
		spec    registry.PreviewSpec
		params  string
		mode    string
		wantErr string
	}{
		{"undeclared", registry.PreviewSpec{}, `{}`, "live", "no preview declared"},
		{"bad mode", registry.PreviewSpec{Params: previewApplyParams{}}, `{}`, "commit", "mode must be"},
		{"not an object", registry.PreviewSpec{Params: previewApplyParams{}}, `[1]`, "live", "JSON object"},
		{"mode contradicts key", registry.PreviewSpec{Params: previewApplyParams{}}, `{"apply":true}`, "preview", "contradicts apply"},
		{"mode contradicts dry_run", registry.PreviewSpec{Params: previewSnakeOnly{}}, `{"dry_run":true}`, "live", "contradicts dry_run"},
		{"keys disagree", registry.PreviewSpec{Params: previewTwoFamilies{}}, `{"apply":true,"dry_run":true}`, "", "disagree"},
		{"spellings disagree", registry.PreviewSpec{Params: previewDryRunParams{}}, `{"dry_run":true,"dryRun":false}`, "", "disagree"},
		{"key not bool", registry.PreviewSpec{Params: previewApplyParams{}}, `{"apply":"yes"}`, "", "true or false"},
		{"key null", registry.PreviewSpec{Params: previewApplyParams{}}, `{"apply":null}`, "", "true or false"},
		{"unread mode key", registry.PreviewSpec{Params: previewApplyParams{}}, `{"dry_run":false}`, "live", "does not read dry_run"},
		{"case variant of a mode key", registry.PreviewSpec{Params: previewApplyParams{}}, `{"APPLY":true}`, "preview", "only in case"},
		{"case variant of dry_run", registry.PreviewSpec{Params: previewSnakeOnly{}}, `{"DRY_RUN":false}`, "preview", "only in case"},
		{"case variant of a LiveOneOf switch", oneOf, `{"Rollback":true}`, "preview", "only in case"},
		{"LiveOneOf live with none", oneOf, `{}`, "live", "exactly one"},
		{"LiveOneOf live with two", oneOf, `{"apply":true,"repair":true}`, "live", "exactly one"},
		{"LiveOneOf preview with one true", oneOf, `{"rollback":true}`, "preview", "contradicts rollback"},
		{"StartCheck", registry.PreviewSpec{Params: previewApplyParams{}, StartCheck: func(_ map[string]json.RawMessage, live bool) error {
			if live {
				return errors.New("nope")
			}
			return nil
		}}, `{}`, "live", "nope"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Resolve(tc.spec, json.RawMessage(tc.params), tc.mode)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("want error containing %q, got %v", tc.wantErr, err)
			}
			if _, ok := errors.AsType[*registry.ModeError](err); !ok {
				t.Fatalf("error %T is not a *ModeError", err)
			}
		})
	}
}

// The StartCheck sees the params Resolve is about to return, with the mode
// keys already written.
func TestPreviewSpec_StartCheckSeesResolvedParams(t *testing.T) {
	var seen map[string]json.RawMessage
	var seenLive bool
	spec := registry.PreviewSpec{Params: previewTwoFamilies{}, StartCheck: func(m map[string]json.RawMessage, live bool) error {
		seen, seenLive = m, live
		return nil
	}}
	if _, err := Resolve(spec, json.RawMessage(`{}`), "live"); err != nil {
		t.Fatal(err)
	}
	if !seenLive || string(seen["apply"]) != "true" || string(seen["dry_run"]) != "false" {
		t.Fatalf("StartCheck saw live=%v %v", seenLive, seen)
	}
}

// encoding/json matches field names case-insensitively, which is why Resolve
// refuses case variants: without that, {"APPLY":true} reaches the Apply field
// of an op whose mode was resolved as a preview.
func TestPreviewSpec_CaseVariantWouldReachTheField(t *testing.T) {
	var p previewApplyParams
	if err := json.Unmarshal([]byte(`{"APPLY":true}`), &p); err != nil || !p.Apply {
		t.Fatalf("encoding/json no longer folds case (got %+v, %v); the refusal may be relaxed", p, err)
	}
}

func decodeMap(t *testing.T, raw json.RawMessage) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("resolved params do not decode: %v (%s)", err, raw)
	}
	return m
}
