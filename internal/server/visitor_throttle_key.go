// file: internal/server/visitor_throttle_key.go
// guid: 7e3a91c5-2b48-4d06-a8f1-5c9d0e72b364

package server

import (
	"net/http"

	"github.com/falkcorp/mediacore/httpapi"

	"github.com/falkcorp/audiobook-organizer/internal/cfaccess"
	servermiddleware "github.com/falkcorp/audiobook-organizer/internal/server/middleware"
)

// visitorThrottleKey is abs.Options.ThrottleKey: the bucket the Audiobookshelf
// surface's own failure throttle (a dead refresh token, an empty credential)
// charges a request to. Behind the tunnel the TCP peer is the connector, shared
// by every visitor, so a throttle keyed on it would let one caller lock out
// everyone.
//
// The bucket is the one cfaccess.ClientAddrTrust.ClientBucket names: the client
// address core's stage 0 attributed through a configured connector, else a
// verified Access assertion's CF-Connecting-IP from this host, else the TCP peer
// whatever headers the caller sends. The assertion is judged by the one Access
// verifier core's extension admits with (WithAccessVerifier). A server given none
// believes no assertion and keys on the peer, which shares a bucket among tunnel
// visitors but never skips one.
func (s *Server) visitorThrottleKey() func(*http.Request) string {
	trust := cfaccess.ClientAddrTrust{
		Verifier:     s.accessVerifier,
		IsLocalPeer:  remoteAddrIsLocal,
		KeyPresented: servermiddleware.KeyPresented,
		IsLANAddr:    isLANAddr,
	}
	return func(r *http.Request) string {
		stage0, attributed := httpapi.ClientAddrFrom(r.Context())
		if !attributed && hasCloudflareMarkers(r) && !tunnelConnectorPeers().contains(r.RemoteAddr) && !remoteAddrIsLocal(r.RemoteAddr) {
			warnUnlistedConnector(r.RemoteAddr)
		}
		return trust.ClientBucket(r, stage0, attributed)
	}
}
