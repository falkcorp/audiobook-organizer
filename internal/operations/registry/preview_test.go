// file: internal/operations/registry/preview_test.go
// guid: 4000c6f3-ba9e-43d9-b294-eb3b2b4b70a8

package registry

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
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

func TestPreviewSpec_Check(t *testing.T) {
	cases := []struct {
		name    string
		spec    PreviewSpec
		wantErr string
	}{
		{"zero is no preview, not an error", PreviewSpec{}, ""},
		{"dry_run and dryRun pointer fields", PreviewSpec{Params: previewDryRunParams{}}, ""},
		{"pointer to params", PreviewSpec{Params: &previewDryRunParams{}}, ""},
		{"apply bool field", PreviewSpec{Params: previewApplyParams{}}, ""},
		{"live bool field", PreviewSpec{Params: previewLiveParams{}}, ""},
		{"two families", PreviewSpec{Params: previewTwoFamilies{}}, ""},
		{"embedded struct is flattened", PreviewSpec{Params: previewEmbedded{}}, ""},
		{"LiveOneOf alone", PreviewSpec{Params: previewOneOf{}, LiveOneOf: []string{"apply", "rollback", "repair"}}, ""},
		{"LiveOneOf without params", PreviewSpec{LiveOneOf: []string{"apply"}}, "without the params type"},
		{"StartCheck without params", PreviewSpec{StartCheck: func(map[string]json.RawMessage, bool) error { return nil }}, "without the params type"},
		{"no mode key", PreviewSpec{Params: previewNoModeKey{}}, "decodes none"},
		{"mode key not bool", PreviewSpec{Params: previewStringApply{}}, "not bool"},
		{"untagged field differs only in case", PreviewSpec{Params: previewUntagged{}}, "only in case"},
		{"tag differs only in case", PreviewSpec{Params: previewCaseVariant{}}, "only in case"},
		{"not a struct", PreviewSpec{Params: map[string]any{}}, "not a struct"},
		{"LiveOneOf field missing", PreviewSpec{Params: previewOneOf{}, LiveOneOf: []string{"apply", "nuke"}}, `no field tagged "nuke"`},
		{"LiveOneOf duplicate", PreviewSpec{Params: previewOneOf{}, LiveOneOf: []string{"apply", "apply"}}, "twice"},
		{"LiveOneOf dry_run", PreviewSpec{Params: previewDryRunParams{}, LiveOneOf: []string{"dry_run"}}, "writes when false"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.spec.Check()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("want error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestPreviewSpec_ModeKeysAreReadOffTheType(t *testing.T) {
	cases := []struct {
		spec     PreviewSpec
		keys     []string
		families []string
	}{
		{PreviewSpec{Params: previewDryRunParams{}}, []string{"dry_run", "dryRun"}, []string{"dry_run"}},
		{PreviewSpec{Params: previewEmbedded{}}, []string{"dry_run", "dryRun"}, []string{"dry_run"}},
		{PreviewSpec{Params: previewApplyParams{}}, []string{"apply"}, []string{"apply"}},
		{PreviewSpec{Params: previewTwoFamilies{}}, []string{"dry_run", "apply"}, []string{"dry_run", "apply"}},
		{PreviewSpec{Params: previewOneOf{}, LiveOneOf: []string{"apply", "rollback", "repair"}}, nil, nil},
		{PreviewSpec{}, nil, nil},
	}
	for _, tc := range cases {
		if got := tc.spec.ModeKeys(); !reflect.DeepEqual(got, tc.keys) {
			t.Errorf("%T ModeKeys = %v, want %v", tc.spec.Params, got, tc.keys)
		}
		if got := tc.spec.ModeFamilies(); !reflect.DeepEqual(got, tc.families) {
			t.Errorf("%T ModeFamilies = %v, want %v", tc.spec.Params, got, tc.families)
		}
	}
}

func previewTestDef() OperationDef {
	return OperationDef{
		ID:           "test.preview-validate",
		Run:          func(context.Context, json.RawMessage, Reporter) error { return nil },
		ResumePolicy: ResumeDrop,
		Liveness:     LivenessManual,
	}
}

func TestValidateOpDef_Preview(t *testing.T) {
	ok := previewTestDef()
	ok.Preview = PreviewSpec{Params: previewApplyParams{}}
	if err := ValidateOpDef(ok); err != nil {
		t.Fatalf("valid preview refused: %v", err)
	}
	cases := map[string]func(*OperationDef){
		"declaration does not check": func(d *OperationDef) { d.Preview = PreviewSpec{Params: previewNoModeKey{}} },
		// The batch flush runs with {"subjects":[...]}, not the request's
		// params, so the resolved mode would be dropped.
		"batchable": func(d *OperationDef) { d.Preview = PreviewSpec{Params: previewApplyParams{}}; d.Batchable = true },
		// A preview merged into a queued live run (or the reverse) runs in
		// the other mode.
		"merge queued params": func(d *OperationDef) {
			d.Preview = PreviewSpec{Params: previewApplyParams{}}
			d.MergeQueuedParams = func(a, _ json.RawMessage) (json.RawMessage, bool, error) { return a, true, nil }
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			d := previewTestDef()
			mutate(&d)
			err := ValidateOpDef(d)
			if err == nil {
				t.Fatalf("ValidateOpDef accepted %s", name)
			}
			if !strings.Contains(err.Error(), "Preview") {
				t.Fatalf("error does not name Preview: %v", err)
			}
		})
	}
	plain := previewTestDef()
	plain.Batchable = true
	if err := ValidateOpDef(plain); err != nil {
		t.Fatalf("a batchable def without a preview is refused: %v", err)
	}
}
