// file: core/kernel/storage_max_batch_test.go
// version: 0.1.0
// guid: 0b7e4a19-c5d2-4f68-9a31-e8d06b2f7c54
// last-edited: 2026-11-28

package kernel

import (
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/falkcorp/mediacore/config"
	"github.com/falkcorp/mediacore/coretest/logcapture"
)

const maxBatchKey = "core.storage.max_batch_bytes"

// warnsAbout is the WARN records that name the key, with their attributes.
func warnsAbout(lc *logcapture.Capture) []map[string]string {
	var out []map[string]string
	for _, r := range lc.Records() {
		if r.Level != slog.LevelWarn || !strings.Contains(r.Message, maxBatchKey) {
			continue
		}
		attrs := map[string]string{}
		r.Attrs(func(a slog.Attr) bool { attrs[a.Key] = a.Value.String(); return true })
		out = append(out, attrs)
	}
	return out
}

// core.storage.max_batch_bytes reaches the store at open, and an out-of-range
// value is clamped, not refused (F5-18 D-d): the key was read by nothing
// before, so an installation may carry any value, and one ignored yesterday must
// not stop the start today. Out of range gives the nearest bound and exactly
// one WARN naming the key, the value given and the value used; in range and
// unset give no WARN.
func TestStorageMaxBatchBytes_ReachesTheStoreAndIsClampedNotRefused(t *testing.T) {
	for _, tc := range []struct {
		name  string
		kv    []string
		want  int64
		given string // "" = no WARN
	}{
		{"unset keeps the 256 MiB default", nil, 256 * mib, ""},
		{"in range is used as given", []string{maxBatchKey, fmt.Sprint(128 * mib)}, 128 * mib, ""},
		{"the floor is used as given", []string{maxBatchKey, fmt.Sprint(minMaxBatchBytes)}, minMaxBatchBytes, ""},
		{"the ceiling is used as given", []string{maxBatchKey, fmt.Sprint(int64(maxMaxBatchBytes))}, maxMaxBatchBytes, ""},
		{"below the floor is clamped to it", []string{maxBatchKey, fmt.Sprint(minMaxBatchBytes - 1)}, minMaxBatchBytes, fmt.Sprint(minMaxBatchBytes - 1)},
		{"a kilobyte is clamped to the floor", []string{maxBatchKey, "1024"}, minMaxBatchBytes, "1024"},
		{"zero is clamped to the floor", []string{maxBatchKey, "0"}, minMaxBatchBytes, "0"},
		{"negative is clamped to the floor", []string{maxBatchKey, "-1"}, minMaxBatchBytes, "-1"},
		{"above the ceiling is clamped to it", []string{maxBatchKey, fmt.Sprint(int64(maxMaxBatchBytes) + 1)}, maxMaxBatchBytes, fmt.Sprint(int64(maxMaxBatchBytes) + 1)},
		{"4 GiB is clamped to the ceiling", []string{maxBatchKey, fmt.Sprint(4 * gib)}, maxMaxBatchBytes, fmt.Sprint(4 * gib)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lc := logcapture.New(t)
			c := testConfig(t, storageMod("alfred", nil))
			c.Logger = lc.Logger()
			c.StoragePath = tempStoragePath(t)
			withCore(&c, tc.kv...)
			k := mustNew(t, c) // a refusal here is the failure
			if got := k.store.db.MaxBatchBytes(); got != tc.want {
				t.Fatalf("the store enforces %d bytes, want %d", got, tc.want)
			}
			warns := warnsAbout(lc)
			if tc.given == "" {
				if len(warns) != 0 {
					t.Fatalf("%d WARN lines about the key for a value in range or unset: %v", len(warns), warns)
				}
				return
			}
			if len(warns) != 1 {
				t.Fatalf("%d WARN lines about the key, want exactly 1: %v", len(warns), warns)
			}
			w := warns[0]
			if w["key"] != maxBatchKey || w["given"] != tc.given || w["used"] != fmt.Sprint(tc.want) {
				t.Fatalf("WARN fields = %v, want key %s, given %s, used %d", w, maxBatchKey, tc.given, tc.want)
			}
		})
	}
}

// config check reports an out-of-range value as a problem naming the key, the
// value and the one a start would use, though a start only clamps it (05-config
// 1.3.6); a value in range and an unset key are clean.
func TestStorageMaxBatchBytes_ConfigCheckFlagsOutOfRange(t *testing.T) {
	check := func(kv ...string) error {
		flags := map[config.Path]string{}
		for i := 0; i+1 < len(kv); i += 2 {
			flags[config.Path(kv[i])] = kv[i+1]
		}
		_, err := CheckConfig(t.Context(), ConfigCheck{
			Config:          config.Options{AppID: "gotham", Environ: []string{}, Flags: flags, Logger: slog.New(slog.DiscardHandler)},
			StateDirDefault: filepath.Join(t.TempDir(), "state"),
		})
		return err
	}
	for _, tc := range []struct {
		name, value string
		used        int64
	}{
		{"below the floor", fmt.Sprint(minMaxBatchBytes - 1), minMaxBatchBytes},
		{"above the ceiling", fmt.Sprint(int64(maxMaxBatchBytes) + 1), maxMaxBatchBytes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := check(maxBatchKey, tc.value)
			if err == nil {
				t.Fatalf("config check passed %s=%s", maxBatchKey, tc.value)
			}
			for _, want := range []string{maxBatchKey, tc.value, fmt.Sprint(tc.used)} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("the problem %q does not contain %q", err, want)
				}
			}
		})
	}
	for name, kv := range map[string][]string{
		"in range": {maxBatchKey, fmt.Sprint(128 * mib)},
		"unset":    nil,
	} {
		if err := check(kv...); err != nil {
			t.Fatalf("config check of a %s value: %v", name, err)
		}
	}
}
