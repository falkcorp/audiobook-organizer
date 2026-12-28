// file: internal/testutil/headparams/headparams_test.go
// guid: 32841394-5d42-4159-8de8-ff38e185953e

package headparams

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestTakeRunCap_UnchangedWithoutTheKey(t *testing.T) {
	for _, raw := range []string{``, `null`, `[1]`, `{"limit":3,"limit":4}`, `{"apply":true}`} {
		n, rest, err := TakeRunCap(json.RawMessage(raw))
		if err != nil || n != 0 || string(rest) != raw {
			t.Fatalf("%q: got %d %q %v, want it back unchanged", raw, n, rest, err)
		}
	}
}

func TestTakeRunCap_TakesTheKeyOutAndKeepsDuplicates(t *testing.T) {
	n, rest, err := TakeRunCap(json.RawMessage(`{"limit":3,"run_cap_applied":2,"limit":4}`))
	if err != nil || n != 2 {
		t.Fatalf("got %d %v", n, err)
	}
	if string(rest) != `{"limit":3,"limit":4}` {
		t.Fatalf("rest = %s: the duplicate must survive for the strict decoder", rest)
	}
	if _, _, err := TakeRunCap(json.RawMessage(`{"run_cap_applied":-1}`)); err == nil {
		t.Fatal("a negative count must be refused")
	}
	if _, _, err := TakeRunCap(json.RawMessage(`{"run_cap_applied":"x"}`)); err == nil {
		t.Fatal("a non-number must be refused")
	}
	n, rest, err = TakeRunCap(json.RawMessage(`{"RUN_CAP_APPLIED":5}`))
	if err != nil || n != 5 || string(rest) != `{}` {
		t.Fatalf("case-variant key: got %d %s %v", n, rest, err)
	}
}

func TestParseDryRun(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		want    bool
		wantErr string
	}{
		{"nil params preview", ``, true, ""},
		{"empty object preview", `{}`, true, ""},
		{"null preview", `null`, true, ""},
		{"unrelated keys preview", `{"limit":5}`, true, ""},
		{"snake false live", `{"dry_run":false}`, false, ""},
		{"camel false live", `{"dryRun":false}`, false, ""},
		{"snake true preview", `{"dry_run":true}`, true, ""},
		{"camel true preview", `{"dryRun":true}`, true, ""},
		{"both agree live", `{"dry_run":false,"dryRun":false}`, false, ""},
		{"disagree refused", `{"dry_run":false,"dryRun":true}`, true, "disagree"},
		{"disagree other way refused", `{"dry_run":true,"dryRun":false}`, true, "disagree"},
		{"malformed refused", `{"dry_run":`, true, "invalid params"},
		{"string not bool refused", `{"dry_run":"false"}`, true, "invalid params"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseDryRun("test.op", json.RawMessage(tc.raw))
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("want error containing %q, got %v", tc.wantErr, err)
				}
				if !strings.HasPrefix(err.Error(), "test.op: ") {
					t.Fatalf("error must name the op: %v", err)
				}
			} else if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("dryRun = %v, want %v", got, tc.want)
			}
		})
	}
}
