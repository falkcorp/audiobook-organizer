// file: cmd/config_check_secret_test.go
// version: 0.1.0
// guid: 8e4a1c72-5b9d-4306-a2f8-d1c7e3b95a04
// last-edited: 2026-11-28

package cmd

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// secretPasswordPath is the operator path of the SMTP password, a secret field
// the projection decodes into a string.
const (
	secretPasswordPath = "integrations.notify.email.password"
	secretPasswordEnv  = "ABO_INTEGRATIONS_NOTIFY_EMAIL_PASSWORD"
	valueMarker        = "batcave-sentinel-9q"
)

// captureSlogOutput sends the default logger to a buffer at debug level.
func captureSlogOutput(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// TestConfigCheck_NeverPrintsASecretFieldsValue (F7-09 D6 r5 M1): the projection's
// error for a value that does not fit its field quoted the value, so a secret
// field's value reached config check's output and the boot's journal, though this
// branch says "never the value". Each cell gives the secret field one value
// through one layer (the operator file, the environment, a --set flag), scalar or
// not, and reads everything the process wrote: config check's output and error,
// the error the boot's own projection (initConfig) returns, and the log.
//
// A scalar fits a string field on every layer, and the environment and --set
// layers hand the projection text, which fits too, so those cells have no error
// to expect: they assert the value is in none of the places, which pins that a
// path that succeeds stays quiet. Only the operator file can hold a non-scalar
// (a YAML list or map), and it must refuse, naming the row.
//
// Mutant: restore %q of the value in appconfig's row error and the file cells
// fail on the sentinel.
func TestConfigCheck_NeverPrintsASecretFieldsValue(t *testing.T) {
	type layer struct {
		name string
		// apply gives the password raw (a YAML scalar or flow list) through the layer
		// and returns the config check arguments.
		apply func(t *testing.T, raw string) []string
		// fileOnly marks the layer that can hold a non-scalar.
		fileOnly bool
	}
	layers := []layer{
		{"operator file", func(t *testing.T, raw string) []string {
			file := filepath.Join(t.TempDir(), "gotham.yaml")
			doc := "integrations:\n  notify:\n    email:\n      password: " + raw + "\n"
			if err := os.WriteFile(file, []byte(doc), 0o600); err != nil {
				t.Fatal(err)
			}
			return []string{"--config", file}
		}, true},
		{"environment", func(t *testing.T, raw string) []string {
			t.Setenv(secretPasswordEnv, raw)
			return nil
		}, false},
		{"--set flag", func(t *testing.T, raw string) []string {
			return []string{"--set", secretPasswordPath + "=" + raw}
		}, false},
	}
	for _, l := range layers {
		for _, v := range []struct {
			name, raw string
			scalar    bool
		}{
			{"list", `["` + valueMarker + `"]`, false},
			{"map", `{k: "` + valueMarker + `"}`, false},
			{"scalar", valueMarker, true},
		} {
			t.Run(l.name+"/"+v.name, func(t *testing.T) {
				isolateInitConfig(t)
				logs := captureSlogOutput(t)
				args := l.apply(t, v.raw)
				out, err := runConfigCheck(t, args...)
				ierr := initConfig()
				refuses := l.fileOnly && !v.scalar
				switch {
				case refuses && err == nil:
					t.Fatalf("config check exited 0 on a non-scalar %s\n%s", secretPasswordPath, out)
				case refuses && !strings.Contains(out, "smtp_password"):
					t.Errorf("config check does not name the row smtp_password:\n%s", out)
				case !refuses && err != nil:
					t.Errorf("config check = %v on a value the projection reads as text:\n%s", err, out)
				}
				if refuses && l.name == "operator file" && ierr == nil {
					// initConfig reads the file only through --config: the same flag.
					t.Errorf("initConfig accepted the value config check refused")
				}
				for what, text := range map[string]string{"config check": out, "initConfig's error": errString(ierr), "the log": logs.String()} {
					if strings.Contains(text, valueMarker) {
						t.Errorf("%s carries the value:\n%s", what, text)
					}
				}
			})
		}
	}
}

// TestConfigCheck_HelpRunsNoProjection (F7-09 D6 r5 minor 1): `config check
// --help` printed its usage and then ran the projection, so a bad value in the
// environment made a help request exit non-zero with a projection error after the
// usage. Help touches no layer.
func TestConfigCheck_HelpRunsNoProjection(t *testing.T) {
	isolateInitConfig(t)
	t.Setenv("ABO_INTEGRATIONS_NOTIFY_EMAIL_PORT", "penguin-gotham-5b2f")
	// The flag package reads -h, -help, --h and --help as help, with a value
	// attached too (r6 m1: --help=true and -h=1 ran the projection and exited 1,
	// because the exact-word match missed them and core printed usage anyway).
	// Mutant: drop the flag.ErrHelp branch of wantsHelp and the valued rows fail.
	for _, flag := range []string{"--help", "-h", "-help", "--h", "--help=true", "-h=1", "-help=true", "--help=false"} {
		out, err := runConfigCheck(t, flag)
		if err != nil {
			t.Errorf("config check %s = %v\n%s", flag, err, out)
		}
		if !strings.Contains(out, "Usage:") {
			t.Errorf("config check %s printed no usage:\n%s", flag, out)
		}
		if strings.Contains(out, "ABO_INTEGRATIONS_NOTIFY_EMAIL_PORT") || strings.Contains(out, "cannot be read as the service reads it") {
			t.Errorf("config check %s ran the projection:\n%s", flag, out)
		}
	}
}

// TestConfigCheck_ProjectsTheSetFlagsItDecodes (F7-09 D6 r5 minor 3): core's check
// decodes the --set flags it is given, but the projection read only the root
// flags, so a bad value given only through --set passed config check and stopped
// serve. The projection now reads the same --set values.
func TestConfigCheck_ProjectsTheSetFlagsItDecodes(t *testing.T) {
	const sentinel = "penguin-gotham-5b2f"
	for _, args := range [][]string{
		{"--set", "integrations.notify.email.port=" + sentinel},
		{"--set=integrations.notify.email.port=" + sentinel},
		{"-set", "integrations.notify.email.port=" + sentinel},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			isolateInitConfig(t)
			out, err := runConfigCheck(t, args...)
			if err == nil {
				t.Fatalf("config check exited 0 on a bad value given through --set\n%s", out)
			}
			if !strings.Contains(out, "integrations.notify.email.port") && !strings.Contains(out, "NOTIFY_EMAIL_PORT") {
				t.Errorf("config check does not name the setting:\n%s", out)
			}
			if strings.Contains(out, sentinel) {
				t.Errorf("config check printed the value:\n%s", out)
			}
		})
	}
	t.Run("a good --set value is accepted", func(t *testing.T) {
		isolateInitConfig(t)
		if out, err := runConfigCheck(t, "--set", "integrations.notify.email.port=587"); err != nil {
			t.Fatalf("config check = %v\n%s", err, out)
		}
	})
}

// TestConfigCheck_YAMLShapedSecretNamesNoValue (F7-09 D6 r6, re-sweep): an operator
// file that holds a secret written unquoted with a leading "*" (a YAML alias) or "!"
// (a tag) made the YAML reader's own error quote the rest of the value, and
// config check, initConfig and the log carried it. The file is the operator's, but
// the output is not private (journal, CI log, terminal share).
// Mutant: core's yamlParseError returns the reader's error, or the tag is named again
// (core/config/precedence.go): the rows fail by name.
func TestConfigCheck_YAMLShapedSecretNamesNoValue(t *testing.T) {
	for name, raw := range map[string]string{
		"an alias":           "*" + valueMarker,
		"a tag":              "!" + valueMarker + " x",
		"an alias in a list": "[*" + valueMarker + "]",
	} {
		t.Run(name, func(t *testing.T) {
			isolateInitConfig(t)
			logs := captureSlogOutput(t)
			file := filepath.Join(t.TempDir(), "gotham.yaml")
			doc := "integrations:\n  notify:\n    email:\n      password: " + raw + "\n"
			if err := os.WriteFile(file, []byte(doc), 0o600); err != nil {
				t.Fatal(err)
			}
			out, err := runConfigCheck(t, "--config", file)
			ierr := initConfig()
			if err == nil || ierr == nil {
				t.Fatalf("a file the reader refuses was accepted: config check = %v, initConfig = %v\n%s", err, ierr, out)
			}
			for what, text := range map[string]string{"config check": out, "initConfig's error": errString(ierr), "the log": logs.String()} {
				if strings.Contains(text, valueMarker) {
					t.Errorf("%s carries the value:\n%s", what, text)
				}
			}
		})
	}
}
