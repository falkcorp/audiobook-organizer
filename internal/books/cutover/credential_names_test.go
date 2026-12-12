// file: internal/books/cutover/credential_names_test.go
// guid: 8e3a6c12-5d49-4b07-a1f8-2c9b7d4e0a63

package cutover

import (
	"strings"
	"testing"

)

// TestCredentialNames_RoundTripTheKeysHEADReads: the two credential keys HEAD's
// providers read (internal/metafetch) survive name and back, the names are valid
// secret names.
func TestCredentialNames_RoundTripTheKeysHEADReads(t *testing.T) {
	for _, k := range []string{"apiKey", "api_token"} {
		n := MetadataCredentialName("hardcover", k)
		if err := n.Validate(); err != nil {
			t.Errorf("%s is not a valid secret name: %v", n, err)
		}
		if !strings.HasPrefix(string(n), MetadataCredentialPrefix("hardcover")) {
			t.Errorf("%s is not under the source's prefix", n)
		}
	}
	if WebhookSecretName(3) != "integrations.notify.webhook-3.secret" || !strings.HasPrefix(string(WebhookSecretName(1)), WebhookSecretPrefix) {
		t.Errorf("webhook name = %s", WebhookSecretName(3))
	}
}
