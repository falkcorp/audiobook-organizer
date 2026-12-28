// file: internal/config/env_only_settings_test.go
// guid: 8c2f4a19-7d3e-4b65-9e10-a5b7c3d9e2f1

package config

import (
	"reflect"
	"testing"
)

func TestInviteConfig_DefaultsAreInert(t *testing.T) {
	c := factoryDefaultConfigForTest()
	if c.InviteMailConfigured() || c.GuestPolicySyncConfigured() {
		t.Fatalf("an unconfigured server must have every invite feature off: %+v", c)
	}
	if c.TunnelConnectorAddrs != "" {
		t.Fatalf("tunnel_connector_addrs default = %q, want empty (no trusted connector)", c.TunnelConnectorAddrs)
	}
	if c.AllowedPeerCIDRs != "" {
		t.Fatalf("allowed_peer_cidrs default = %q, want empty (allow every peer, with a startup warning)", c.AllowedPeerCIDRs)
	}
}

func TestInviteConfig_PartialSettingsStayInert(t *testing.T) {
	c := Config{CFAccountID: "acct", CFGuestsPolicyID: "pol"}
	if c.GuestPolicySyncConfigured() {
		t.Fatal("policy sync without its API token must be inert")
	}
	if (&Config{SMTPHost: "h"}).InviteMailConfigured() {
		t.Fatal("mail without a From address must be unconfigured")
	}
}

func TestInviteConfig_BaseURLFallbacks(t *testing.T) {
	c := Config{OAuthRedirectBaseURL: "https://sso.example.com/"}
	if got := c.InviteBaseURL("http://ext"); got != "https://sso.example.com" {
		t.Fatalf("got %q, want the oauth redirect base", got)
	}
	if got := (&Config{}).InviteBaseURL("http://ext/"); got != "http://ext" {
		t.Fatalf("got %q, want the external URL", got)
	}
	if got := (&Config{}).InviteBaseURL(""); got != "" {
		t.Fatalf("got %q, want empty", got)
	}
}

func TestGuestServiceTokens_FlagAndSettings(t *testing.T) {
	full := Config{CFGuestServiceTokens: true, CFAccountID: "a", CFPolicyAPIToken: "t", CFServiceAuthPolicyID: "p"}
	if !full.GuestServiceTokensEnabled() || full.GuestServiceTokensMisconfigured() {
		t.Fatal("a complete configuration must be enabled")
	}
	for name, mut := range map[string]func(*Config){
		"flag off":   func(c *Config) { c.CFGuestServiceTokens = false },
		"no account": func(c *Config) { c.CFAccountID = "" },
		"no token":   func(c *Config) { c.CFPolicyAPIToken = "" },
		"no policy":  func(c *Config) { c.CFServiceAuthPolicyID = "" },
		// The books policy must not be the guest email policy.
		"same policy as the guests policy": func(c *Config) { c.CFGuestsPolicyID, c.CFServiceAuthPolicyID = "Pol-1", " pol-1 " },
	} {
		c := full
		mut(&c)
		if c.GuestServiceTokensEnabled() {
			t.Errorf("%s: still enabled", name)
		}
		if name != "flag off" && !c.GuestServiceTokensMisconfigured() {
			t.Errorf("%s: flag on but incomplete must be reported as misconfigured", name)
		}
	}
	if (&Config{}).GuestServiceTokensEnabled() {
		t.Fatal("the zero Config (default) must be off")
	}
}

func TestGuestServiceTokens_DefaultOff(t *testing.T) {
	c := factoryDefaultConfigForTest()
	if c.CFGuestServiceTokens || c.InviteEmailServiceToken || c.CFServiceAuthPolicyID != "" {
		t.Fatalf("defaults must be off/empty: %+v", c)
	}
}

// The invite sender dials smtp_host unguarded because only the operator can set
// it. A JSON name on any SMTP setting would let a settings write reach the host:
// move the sender to the notify/email instance's guarded dial first
// (docs/agent-tasks/platform-core/seams.d/F7-09-T2.md, obligation 3).
func TestInviteConfig_SMTPIsEnvironmentOnly(t *testing.T) {
	for _, name := range []string{"SMTPHost", "SMTPPort", "SMTPUsername", "SMTPPassword", "SMTPFrom"} {
		f, ok := reflect.TypeFor[Config]().FieldByName(name)
		if !ok || f.Tag.Get("json") != "-" {
			t.Errorf("Config.%s json tag = %q (found %v), want \"-\"", name, f.Tag.Get("json"), ok)
		}
	}
}
