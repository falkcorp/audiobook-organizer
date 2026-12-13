// file: internal/books/cutover/credential_names.go
// guid: 4b8e1d93-7a20-4c65-8f3b-9d0c5e2a6f17

package cutover

import (
	"fmt"

	"github.com/falkcorp/mediacore/secrets"
)

// The secret names M2 gives the secrets that live inside class-i values, shared
// with the layer that reads and writes them after the flip (internal/books
// config_residual.go), so the two cannot drift.

// MetadataCredentialPrefix is the prefix of the secrets that hold the
// credentials of metadata source sourceID.
func MetadataCredentialPrefix(sourceID string) string {
	return "integrations.metadata." + sourceID + ".credentials."
}

// MetadataCredentialName is the secret that holds credential key k of metadata
// source sourceID: HEAD's camel-case key as a name segment.
func MetadataCredentialName(sourceID, k string) secrets.Name {
	return secrets.Name(MetadataCredentialPrefix(sourceID) + snakeSegment(k))
}

// WebhookSecretName is the secret of the nth (from 1) webhook instance.
func WebhookSecretName(n int) secrets.Name {
	return secrets.Name(fmt.Sprintf("integrations.notify.webhook-%d.secret", n))
}

// WebhookSecretPrefix is the name prefix every webhook instance's secret
// shares.
const WebhookSecretPrefix = "integrations.notify.webhook-"

// PluginSettingsName is the secret that holds the settings map of plugin id.
func PluginSettingsName(id string) secrets.Name {
	return secrets.Name("modules.books.plugins." + id + ".settings")
}

// PluginSettingsPrefix and PluginSettingsSuffix bracket a plugin id in a
// PluginSettingsName.
const (
	PluginSettingsPrefix = "modules.books.plugins."
	PluginSettingsSuffix = ".settings"
)
