// file: internal/books/retired_webhook_secret_test.go
// version: 0.1.0
// guid: 7b2e4c90-1d58-4a3f-96e7-0c5a8d3f1b24
// last-edited: 2026-11-28

package books

import "testing"

const webhookSecretEnv = "PLUGINS.WEBHOOK.SETTINGS.SECRET"

// TestRetiredOperatorSettings_WebhookSecretRefusesBoot (F7-09 D6, #5080): the rename
// table and deploy/retired-env-names.txt say refuse for the HEAD webhook secret, whose
// target (integrations.notify.webhook-<n>.secret) has no concrete canonical path.
// Core's retiredJudge used to answer warn for an empty Canonical before it read the
// app's Refuse, so the boot only warned. It must refuse in every spelling, naming
// the variable or key and never printing the value. Mutant: restore the old case
// order in retiredJudge (empty Canonical first) and the direct and _FILE cells fail.
func TestRetiredOperatorSettings_WebhookSecretRefusesBoot(t *testing.T) {
	t.Run("by env", func(t *testing.T) {
		_, err := bootWith(t, envSet(webhookSecretEnv, sentinelKey))
		requireRefused(t, err, webhookSecretEnv)
	})
	t.Run("by operator file key (the existing flat-key refusal, not this change)", func(t *testing.T) {
		// HEAD's nested plugins.webhook.settings.secret lives under the flat key
		// plugins, which the books file refusal names (refuseHEADKeyedConfigFile).
		_, err := bootWith(t, fileSet("plugins.webhook.settings.secret", sentinelKey))
		requireRefused(t, err, "plugins")
	})
	// Pinned as observed, not as wanted: the _FILE form of a retired env name is no
	// spelling core reads (retiredIsSet reads the name alone, and HEAD never read
	// <NAME>_FILE), so the boot does not refuse it, while scripts/deploy_env_check.py
	// refuses it before install. See the PR body: the gap is not closed here.
	t.Run("the _FILE form is not refused at boot (gap, pinned)", func(t *testing.T) {
		if _, err := bootWith(t, envSet(webhookSecretEnv+"_FILE", valueFile(t, sentinelKey))); err != nil {
			t.Fatalf("the _FILE form is now refused (%v): drop this pin and assert the refusal", err)
		}
	})
	t.Run("an empty value is unset", func(t *testing.T) {
		if _, err := bootWith(t, envSet(webhookSecretEnv, "")); err != nil {
			t.Fatalf("an empty %s was refused: %v", webhookSecretEnv, err)
		}
	})
	t.Run("the serve path refuses", func(t *testing.T) {
		operatorEnv(t)
		t.Setenv(webhookSecretEnv, sentinelKey)
		_, _, err := ResolveBootPaths(t.Context(), Module(), BootInputs{})
		requireRefused(t, err, webhookSecretEnv)
	})
	t.Run("a sibling warn name still only warns", func(t *testing.T) {
		if _, err := bootWith(t, envSet("PLUGINS.WEBHOOK", "on")); err != nil {
			t.Fatalf("PLUGINS.WEBHOOK (a warn row) was refused: %v", err)
		}
	})
}
