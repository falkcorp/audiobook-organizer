// file: internal/cfaccess/claims.go
// guid: 5814ad18-d88e-4067-aff0-4805fc177d91

package cfaccess

import (
	"strings"

	coreauth "github.com/falkcorp/mediacore/auth"
)

// Provider is the provider name of a Cloudflare Access person. It is stored with
// every linked account, so it never changes.
const Provider = "cfaccess"

// IdentityClaims is the person a verified assertion names. Subject is the
// token's stable id: an account is matched and linked by (provider, subject),
// never by e-mail alone. A verified person is not an authorized one; the
// admission policy's allow-list decides that.
type IdentityClaims struct {
	Provider      string
	Subject       string
	Email         string
	EmailVerified bool
	Name          string
}

// ParseAllowedEmails splits the comma-separated allow-list setting into
// normalized addresses, dropping empty entries. An empty list admits nobody.
func ParseAllowedEmails(csv string) []string {
	parts := strings.Split(csv, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = coreauth.NormalizeEmail(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
