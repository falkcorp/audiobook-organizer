// file: internal/config/bootstrap_key_ttl_test.go
// guid: 9a2f7c48-1e5b-4d93-b6a0-3c8d1f2e7b59

package config

import (
	"encoding/json"
	"testing"
)

// The stored config blob once carried "bootstrap_key_ttl_days": 30 (the old
// viper default, materialized on every save). Loading such a blob must not
// make the legacy setting look configured, or every boot would use 24h and
// warn instead of using 8h.
func TestBootstrapKeyTTL_NotReadFromConfigBlob(t *testing.T) {
	var c Config
	if err := json.Unmarshal([]byte(`{"bootstrap_key_ttl_days":30,"bootstrap_key_ttl":"720h"}`), &c); err != nil {
		t.Fatal(err)
	}
	if c.BootstrapKeyTTLDays != 0 || c.BootstrapKeyTTL != "" {
		t.Fatalf("blob keys leaked into the config: days=%d ttl=%q", c.BootstrapKeyTTLDays, c.BootstrapKeyTTL)
	}
	raw, err := json.Marshal(Config{BootstrapKeyTTL: "8h", BootstrapKeyTTLDays: 3})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	for _, k := range []string{"bootstrap_key_ttl", "bootstrap_key_ttl_days"} {
		if _, ok := m[k]; ok {
			t.Errorf("%s must not be written to the config blob / GET /config", k)
		}
	}
}
