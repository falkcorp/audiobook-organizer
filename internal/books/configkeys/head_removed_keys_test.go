// file: internal/books/configkeys/head_removed_keys_test.go
// guid: 14ccf5e1-d274-47f6-968a-3d4818111606

package configkeys

import (
	"strings"
	"testing"
)

func TestHeadRemovedKeys(t *testing.T) {
	if len(headRemovedKeys) != 23 {
		t.Fatalf("len = %d", len(headRemovedKeys))
	}
	if msg, ok := headRemovedKeyMessage("enable_sqlite"); !ok || !strings.Contains(msg, "PebbleDB is the only backend") {
		t.Fatalf("enable_sqlite: %q %v", msg, ok)
	}
	if _, ok := headRemovedKeyMessage("root_dir"); ok {
		t.Fatal("root_dir is not a removed key")
	}
	if msg, _ := headRemovedKeyMessage("auth_rate_limit_per_minute"); !strings.HasSuffix(msg, "not a setting") {
		t.Fatalf("composed message = %q", msg)
	}
	for _, rk := range headRemovedKeys {
		if rk.key == "" || rk.message == "" {
			t.Errorf("empty entry %+v", rk)
		}
	}
	m := map[string]any{"a": map[string]any{"b": 1}, "x.y": 2}
	if !headHasConfigKey(m, "a.b") || !headHasConfigKey(m, "x.y") || headHasConfigKey(m, "a.c") || headHasConfigKey(m, "a.b.c") || headHasConfigKey(m, "q") {
		t.Fatal("headHasConfigKey")
	}
}
