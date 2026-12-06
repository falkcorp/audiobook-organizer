// file: internal/books/appconfig/secret_values_test.go
// version: 0.1.0
// guid: 5c2e8b94-1d6a-4f37-9a05-b8e3d7c1f462
// last-edited: 2026-11-28

package appconfig

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	coreconfig "github.com/falkcorp/mediacore/config"
)

// valueMarker is the secret the cells below put at a secret field. It
// must appear in no error text and no log line the engine produces.
const valueMarker = "batcave-sentinel-9q"

// secretFieldPath is the passthrough path of smtp_password, a secret row whose
// operator value the projection reads and decodes into a string field.
const secretFieldPath = "integrations.notify.email.password"

// captureSlog sends the default logger (which the engine's logger writes to) to
// a buffer at debug level for the length of the test.
func captureSlog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// TestEngine_NeverFormatsASecretFieldsValue (F7-09 D6 r5 M1): the projection's
// "does not fit" error quoted the value it refused (%q of the stored JSON). A
// secret field's value reached the error, and through it config check's output,
// the boot journal and an Update's error and its post-commit log line. The text
// now names the row, the type the field needs and the JSON kind it got.
//
// Each cell gives the engine one value at the secret field, as an operator layer
// supplies it, and reads every place the engine writes it: the error Rebuild
// returns, the error an Update returns when its commit re-projects into the
// failure, and the log line that re-projection writes. A scalar fits a string
// field (a number or boolean is read as its text), so those cells assert the
// projection succeeds and writes nothing carrying the value, which pins that the
// scalar path stays quiet too.
//
// Mutant: restore `%q` of the value in the row's error (engine.go set) and the
// non-scalar cells fail on the sentinel.
func TestEngine_NeverFormatsASecretFieldsValue(t *testing.T) {
	for _, c := range []struct {
		name    string
		raw     string
		wantErr bool
		kind    string
	}{
		{"array", `["` + valueMarker + `"]`, true, "array"},
		{"object", `{"k":"` + valueMarker + `"}`, true, "object"},
		{"nested", `[{"k":["` + valueMarker + `"]}]`, true, "array"},
		{"string", `"` + valueMarker + `"`, false, ""},
		{"number", `1234567.5`, false, ""},
		{"boolean", `true`, false, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			logs := captureSlog(t)
			e, f, _ := engineOver(t)
			f.pass[secretFieldPath] = coreconfig.OperatorValue{Value: json.RawMessage(c.raw), By: "env ABO_X"}
			rerr := e.Rebuild(t.Context())
			if (rerr != nil) != c.wantErr {
				t.Fatalf("Rebuild(%s) = %v, want an error: %v", c.raw, rerr, c.wantErr)
			}
			// The commit hook re-projects: a failure there is logged, and the
			// Update that caused it returns it.
			_, uerr := e.Update(t.Context(), adminActor, set("log_level", `"debug"`))
			if c.wantErr {
				if !contains(rerr, "smtp_password") || !contains(rerr, "string") || !contains(rerr, c.kind) {
					t.Errorf("Rebuild error = %v, want it to name smtp_password, the type string and the kind %s", rerr, c.kind)
				}
				if uerr == nil {
					t.Error("an Update that re-projects into the failure returned nil")
				}
				if !strings.Contains(logs.String(), "smtp_password") {
					t.Errorf("the failed re-projection logged nothing naming the row:\n%s", logs)
				}
			} else if uerr != nil {
				t.Errorf("Update = %v on a value the projection accepts", uerr)
			}
			for what, text := range map[string]string{
				"the Rebuild error": errText(rerr), "the Update error": errText(uerr), "the log": logs.String(),
			} {
				for _, leak := range []string{valueMarker, "1234567", `["`, `{"`} {
					if strings.Contains(text, leak) {
						t.Errorf("%s carries the value (%q):\n%s", what, leak, text)
					}
				}
			}
		})
	}
}

// TestEngine_RowErrorNamesKindNotValue pins the text itself, for every kind the
// projection can be handed and any field type: the row, the type, the kind.
func TestEngine_RowErrorNamesKindNotValue(t *testing.T) {
	for raw, kind := range map[string]string{
		`["` + valueMarker + `"]`: "array", `{"a":"` + valueMarker + `"}`: "object",
		`"` + valueMarker + `"`: "string", `-12.5`: "number", `false`: "boolean", `null`: "null", ``: "value (empty)",
	} {
		if got := jsonKind(json.RawMessage(raw)); got != kind {
			t.Errorf("jsonKind(%q) = %q, want %q", raw, got, kind)
		}
	}
	e, f, _ := engineOver(t)
	f.pass["integrations.notify.email.port"] = coreconfig.OperatorValue{Value: json.RawMessage(`"` + valueMarker + `"`)}
	// A string for an int field is passthroughTyped's refusal (names the row, key
	// and layer, never the value); a decode refusal of the same shape is the
	// engine's. Neither may quote the value.
	err := e.Rebuild(t.Context())
	if err == nil || strings.Contains(err.Error(), valueMarker) {
		t.Errorf("Rebuild = %v, want a refusal that does not quote the value", err)
	}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
