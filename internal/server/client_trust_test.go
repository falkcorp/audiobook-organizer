// file: internal/server/client_trust_test.go
// guid: a4acf753-a843-41d6-8769-4d28540be7e1

package server

import (
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/cfaccess"

	"github.com/gin-gonic/gin"
)

// TestTrustedClientIP pins the rule itself.
func TestTrustedClientIP(t *testing.T) {
	gin.SetMode(gin.TestMode)
	local := func(addr string) bool {
		return strings.HasPrefix(addr, "127.") || strings.HasPrefix(addr, "[::1]") || strings.HasPrefix(addr, "::1")
	}
	connectors, _ := parseConnectorPeers("198.51.100.20, 2001:db8::20")
	tests := []struct {
		name     string
		remote   string
		header   string
		verified bool
		want     string
		wantOK   bool
	}{
		{"connector, valid header", "198.51.100.20:5000", "203.0.113.9", false, "203.0.113.9", true},
		{"connector, header with spaces", "198.51.100.20:5000", " 203.0.113.9 ", false, "203.0.113.9", true},
		{"connector, ipv6 header normalised", "198.51.100.20:5000", "2001:DB8:0:0:0:0:0:1", false, "2001:db8::1", true},
		{"ipv6 connector, valid header", "[2001:db8::20]:5000", "203.0.113.9", false, "203.0.113.9", true},
		{"connector, no header", "198.51.100.20:5000", "", false, "198.51.100.20", false},
		{"connector, garbage header", "198.51.100.20:5000", "evil", false, "198.51.100.20", false},
		{"local peer, verified Access, valid header", "127.0.0.1:5000", "203.0.113.9", true, "203.0.113.9", true},
		{"local peer, verified Access, no header", "127.0.0.1:5000", "", true, "127.0.0.1", false},
		{"local peer, header but no Access", "127.0.0.1:5000", "203.0.113.9", false, "127.0.0.1", false},
		{"local peer, garbage header, no Access", "127.0.0.1:5000", "evil", false, "127.0.0.1", false},
		{"local ipv6 peer, header but no Access", "[::1]:5000", "198.51.100.4", false, "::1", false},
		{"public peer, forged header: keyed on the peer", "198.51.100.7:5000", "203.0.113.9", false, "198.51.100.7", true},
		{"public peer, verified Access, forged header: keyed on the peer", "198.51.100.7:5000", "203.0.113.9", true, "198.51.100.7", true},
		{"unlisted private connector with a header: keyed on the peer", "10.0.0.11:5000", "203.0.113.9", false, "10.0.0.11", true},
		{"direct peer, no header", "198.51.100.7:5000", "", false, "198.51.100.7", true},
		{"direct private peer, no header", "10.0.0.50:5000", "", false, "10.0.0.50", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := gin.New()
			if err := r.SetTrustedProxies(nil); err != nil {
				t.Fatal(err)
			}
			r.Use(func(c *gin.Context) {
				if tt.verified {
					cfaccess.MarkCFAccessVerified(c)
				}
			})
			var gotIP string
			var gotOK bool
			r.GET("/x", func(c *gin.Context) {
				gotIP, gotOK = trustedClientIP(c, clientTrust{isLocalPeer: local, connectors: connectors})
				c.Status(http.StatusOK)
			})
			req := httptest.NewRequest(http.MethodGet, "/x", nil)
			req.RemoteAddr = tt.remote
			if tt.header != "" {
				req.Header.Set("CF-Connecting-IP", tt.header)
			}
			r.ServeHTTP(httptest.NewRecorder(), req)
			if gotIP != tt.want || gotOK != tt.wantOK {
				t.Fatalf("trustedClientIP = (%q, %v), want (%q, %v)", gotIP, gotOK, tt.want, tt.wantOK)
			}
		})
	}
}

func TestParseConnectorPeers(t *testing.T) {
	peers, bad := parseConnectorPeers(" 192.0.2.5 ,, ::ffff:192.0.2.6, not-an-ip,2001:db8::5")
	if len(peers) != 3 || len(bad) != 1 || bad[0] != (connectorReject{"not-an-ip", rejectNotIP}) {
		t.Fatalf("peers=%v bad=%v", peers, bad)
	}
	for addr, want := range map[string]bool{
		"192.0.2.5:80": true, "192.0.2.6:80": true, "[2001:db8::5]:80": true, "192.0.2.5": true,
		"192.0.2.7:80": false, "not-an-address": false, "": false,
	} {
		if got := peers.contains(addr); got != want {
			t.Fatalf("contains(%q) = %v, want %v", addr, got, want)
		}
	}
	if (connectorPeers(nil)).contains("192.0.2.5:80") {
		t.Fatal("no configured connector must trust no peer")
	}
}

func TestRemoteAddrIsLocal(t *testing.T) {
	tests := []struct {
		addr string
		want bool
	}{
		{"127.0.0.1:5000", true},
		{"[::1]:5000", true},
		{"127.0.0.1", true},
		{"192.0.2.55:5000", false},
		{"[2001:db8::1]:5000", false},
		{"not-an-address", false},
		{"", false},
	}
	for _, tt := range tests {
		if got := remoteAddrIsLocal(tt.addr); got != tt.want {
			t.Errorf("remoteAddrIsLocal(%q) = %v, want %v", tt.addr, got, tt.want)
		}
	}
}

// piConnectors are the production shape: three tunnel connectors on other LAN
// hosts, connecting from private addresses that are not this host.
var piConnectors = []string{"10.0.0.11", "10.0.0.12", "10.0.0.13"}

// cfHeaders is what a tunnel request from visitor carries.
func cfHeaders(visitor string) map[string]string {
	return map[string]string{"CF-Connecting-IP": visitor, "Cf-Ray": "8c0ffee-LHR"}
}

func TestHasCloudflareMarkers(t *testing.T) {
	for name, tt := range map[string]struct {
		hdr    map[string]string
		cookie bool
		want   bool
	}{
		"none":             {nil, false, false},
		"unrelated":        {map[string]string{"X-Request-Id": "1"}, false, false},
		"CF-Connecting-IP": {map[string]string{"CF-Connecting-IP": "203.0.113.1"}, false, true},
		"Cf-Ray":           {map[string]string{"Cf-Ray": "x"}, false, true},
		"Cf-Access-Jwt":    {map[string]string{"Cf-Access-Jwt-Assertion": "x"}, false, true},
		"CF_Authorization": {nil, true, true},
	} {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/x", nil)
			for k, v := range tt.hdr {
				req.Header.Set(k, v)
			}
			if tt.cookie {
				req.AddCookie(&http.Cookie{Name: "CF_Authorization", Value: "x"})
			}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = req
			if got := hasCloudflareMarkers(c); got != tt.want {
				t.Fatalf("hasCloudflareMarkers = %v, want %v", got, tt.want)
			}
		})
	}
}

// NIT6: a LAN IPv6 peer is keyed on its full address, as bootstrap keys a
// direct LAN peer: every device on an IPv6 LAN shares one /64, so a /64 key
// would let one device spend every other device's budget. A public IPv6
// address still groups by /64.
func TestClientPrefixKey_LANIPv6KeepsItsFullAddress(t *testing.T) {
	for in, want := range map[string]string{
		"10.0.0.5":                "10.0.0.5",
		"::ffff:10.0.0.5":         "10.0.0.5",
		"fd12:3456:789a:1::5":     "fd12:3456:789a:1::5",
		"fe80::1%en0":             "fe80::1",
		"::1":                     "::1",
		"2001:db8:5:6::1":         "2001:db8:5:6::/64",
		"2001:db8:5:6:aaaa::9999": "2001:db8:5:6::/64",
	} {
		got, ok := clientPrefixKey(in)
		if !ok || got != want {
			t.Errorf("clientPrefixKey(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
}

// len reports how many values the set holds. Test-only.
func (o *onceSet) len() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.seen)
}

// NIT3: a private peer that is not a listed connector but sends Cloudflare
// headers is warned about once per address, so a missing
// TUNNEL_CONNECTOR_ADDRS entry is visible; public peers and listed
// connectors are not remembered.
func TestTrustedClientIP_WarnsOncePerUnlistedPrivateConnector(t *testing.T) {
	saved := unlistedConnectors
	unlistedConnectors = newOnceSet(unlistedConnectorWarnCap)
	t.Cleanup(func() { unlistedConnectors = saved })
	listed, _ := parseConnectorPeers(piConnectors[0])
	trust := clientTrust{isLocalPeer: func(string) bool { return false }, connectors: listed}
	call := func(peer string, hdr map[string]string) {
		req := httptest.NewRequest(http.MethodGet, "/x", nil)
		req.RemoteAddr = peer + ":4000"
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = req
		trustedClientIP(c, trust)
	}
	for range 3 {
		call(piConnectors[1], cfHeaders("203.0.113.7")) // unlisted Pi
	}
	if n := unlistedConnectors.len(); n != 1 {
		t.Fatalf("an unlisted Pi sending Cf headers three times: %d remembered, want 1", n)
	}
	call(piConnectors[0], cfHeaders("203.0.113.7")) // listed connector
	call("198.51.100.20", cfHeaders("203.0.113.7")) // public peer forging headers
	call(piConnectors[2], nil)                      // private peer, no markers
	if n := unlistedConnectors.len(); n != 1 {
		t.Fatalf("listed, public and marker-less peers were remembered: %d, want 1", n)
	}
}

// The remembered set is bounded, and says once that it stopped.
func TestOnceSet_Bounded(t *testing.T) {
	o := newOnceSet(2)
	got := []onceSetResult{o.add("a"), o.add("a"), o.add("b"), o.add("c"), o.add("d"), o.add("a")}
	want := []onceSetResult{onceSetAdded, onceSetSeen, onceSetAdded, onceSetFull, onceSetSeen, onceSetSeen}
	if !slices.Equal(got, want) {
		t.Fatalf("add results %v, want %v", got, want)
	}
	if o.len() != 2 {
		t.Fatalf("set holds %d, want 2", o.len())
	}
}

// A zoneless IPv6 link-local connector entry would trust that address on
// every interface, so it is rejected (and not trusted); a zoned one matches
// only with its zone; global, ULA and IPv4 entries stay zone-free, and a
// zone on them is ignored.
func TestParseConnectorPeers_LinkLocalNeedsItsZone(t *testing.T) {
	withFakeHost(t)
	peers, rejected := parseConnectorPeers("fe80::5%en0, fe80::6, 10.0.0.9, fd12:3456:789a:1::11%en0, 2001:db8::5")
	if len(rejected) != 1 || rejected[0] != (connectorReject{"fe80::6", rejectNoZone}) {
		t.Fatalf("rejected=%v, want only fe80::6, for its missing zone", rejected)
	}
	if len(peers) != 4 {
		t.Fatalf("peers=%v, want 4", peers)
	}
	for addr, want := range map[string]bool{
		"[fe80::5%en0]:4000":              true,
		"fe80::5%en0":                     true,
		"[fe80::5%en1]:4000":              false,
		"[fe80::5]:4000":                  false,
		"fe80::5":                         false,
		"[fe80::6%en0]:4000":              false, // the rejected zoneless entry trusts nothing
		"[fe80::6]:4000":                  false,
		"10.0.0.9:4000":                   true,
		"[::ffff:10.0.0.9]:4000":          true,
		"[fd12:3456:789a:1::11]:4000":     true,
		"[fd12:3456:789a:1::11%en3]:4000": true,
		"[2001:db8::5%eth0]:4000":         true,
	} {
		if got := peers.contains(addr); got != want {
			t.Errorf("contains(%q) = %v, want %v", addr, got, want)
		}
	}
}

// parseTrustAddr keeps the zone only on an IPv6 link-local address.
func TestParseTrustAddr(t *testing.T) {
	for in, want := range map[string]string{
		"[fe80::5%en0]:4000":      "fe80::5%en0",
		"fe80::5%en0":             "fe80::5%en0",
		"[fe80::5]:4000":          "fe80::5",
		"[fd12::1%en0]:4000":      "fd12::1",
		"[2001:db8::1%eth0]:4000": "2001:db8::1",
		"[::ffff:10.0.0.1]:4000":  "10.0.0.1",
		"10.0.0.1":                "10.0.0.1",
	} {
		a, ok := parseTrustAddr(in)
		if !ok || a.String() != want {
			t.Errorf("parseTrustAddr(%q) = %v, %v; want %s", in, a, ok, want)
		}
	}
	if _, ok := parseTrustAddr("not-an-address"); ok {
		t.Error("parseTrustAddr accepted garbage")
	}
}

// fakeHost counts the interface lookups a test makes. configZones is what
// resolveZone (config parsing) knows, zone -> interface name; a test may add
// to it to bring an interface up.
type fakeHost struct {
	zoneLookups, hostLookups, resolves atomic.Int32
	configZones                        map[string]string
}

// ipNet is cidr ("2001:db8:1::2/64") as an interface address: the address
// with its prefix length.
func ipNet(t *testing.T, cidr string) net.Addr {
	t.Helper()
	ip, n, err := net.ParseCIDR(cidr)
	if err != nil {
		t.Fatal(err)
	}
	return &net.IPNet{IP: ip, Mask: n.Mask}
}

// withOnLinkIfaces describes this host's interfaces for the on-link prefix
// list and empties its cache, before and after the test.
func withOnLinkIfaces(t *testing.T, ifaces ...onLinkIface) {
	t.Helper()
	resetOnLink := func() {
		onLinkCache.mu.Lock()
		onLinkCache.at, onLinkCache.prefixes = time.Time{}, nil
		onLinkCache.mu.Unlock()
	}
	saved := hostOnLinkIfaces
	hostOnLinkIfaces = func() ([]onLinkIface, error) { return ifaces, nil }
	resetOnLink()
	t.Cleanup(func() {
		hostOnLinkIfaces = saved
		resetOnLink()
	})
}

// withFakeHost describes a host for the trust code: en0 (index 2) owns
// fe80::5 and 10.0.0.2, en1 (index 3) owns 192.0.2.1, and an up broadcast
// interface carries 2001:db8:1::2/64. Config parsing also accepts EN0 for
// en0 (case folding); the trust path does not. It counts interface lookups.
func withFakeHost(t *testing.T) *fakeHost {
	t.Helper()
	fh := &fakeHost{configZones: map[string]string{"en0": "en0", "2": "en0", "EN0": "en0", "en1": "en1", "3": "en1"}}
	byZone := map[string][]netip.Addr{
		"en0": {netip.MustParseAddr("fe80::5"), netip.MustParseAddr("10.0.0.2")},
		"en1": {netip.MustParseAddr("192.0.2.1")},
	}
	trustNames := map[string]string{"en0": "en0", "2": "en0", "en1": "en1", "3": "en1"}
	savedResolve, savedZone, savedHost := resolveZone, zoneInterfaceAddrs, hostInterfaceAddrs
	resolveZone = func(zone string) (string, zoneMatch) {
		fh.resolves.Add(1)
		if n, ok := fh.configZones[zone]; ok {
			return n, zoneFound
		}
		return "", zoneUnknown
	}
	zoneInterfaceAddrs = func(zone string) ([]netip.Addr, error) {
		fh.zoneLookups.Add(1)
		n, ok := trustNames[zone]
		if !ok {
			return nil, fmt.Errorf("no interface %q", zone)
		}
		return byZone[n], nil
	}
	hostInterfaceAddrs = func() ([]netip.Addr, error) {
		fh.hostLookups.Add(1)
		return slices.Concat(byZone["en0"], byZone["en1"]), nil
	}
	withOnLinkIfaces(t, onLinkIface{flags: net.FlagUp | net.FlagBroadcast, addrs: []net.Addr{ipNet(t, "2001:db8:1::2/64")}})
	t.Cleanup(func() {
		resolveZone, zoneInterfaceAddrs, hostInterfaceAddrs = savedResolve, savedZone, savedHost
	})
	return fh
}

// A link-local peer is this host only when the interface its zone names
// (by name or numeric index) owns the address; the same address with another
// zone, or no zone, is not local. Other addresses match on any interface.
func TestRemoteAddrIsLocal_MismatchedZoneIsNotLocal(t *testing.T) {
	withFakeHost(t)
	for addr, want := range map[string]bool{
		"[fe80::5%en0]:4000": true,
		"[fe80::5%2]:4000":   true,
		"[fe80::5%en1]:4000": false,
		"[fe80::5%3]:4000":   false,
		"[fe80::5%en9]:4000": false,
		"[fe80::5]:4000":     false,
		"[fe80::6%en0]:4000": false,
		"10.0.0.2:4000":      true,
		"192.0.2.1:4000":     true,
		"10.0.0.3:4000":      false,
		"127.0.0.1:4000":     true,
	} {
		if got := remoteAddrIsLocal(addr); got != want {
			t.Errorf("remoteAddrIsLocal(%q) = %v, want %v", addr, got, want)
		}
	}
}

// S1: the local-peer check asks the kernel once per request, and not at all
// for a configured connector: a connector request makes no interface lookup,
// a link-local peer looks up only its own interface, and any other peer
// makes one whole-host lookup.
func TestTrustedClientIP_InterfaceLookups(t *testing.T) {
	fh := withFakeHost(t)
	connectors, rejected := parseConnectorPeers("10.0.0.9, fe80::9%en0")
	if len(rejected) != 0 {
		t.Fatal(rejected)
	}
	trust := clientTrust{isLocalPeer: remoteAddrIsLocal, connectors: connectors}
	call := func(remote string) {
		req := httptest.NewRequest(http.MethodGet, "/invite/x", nil)
		req.RemoteAddr = remote
		req.Header.Set("CF-Connecting-IP", "203.0.113.5")
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = req
		trustedClientIP(c, trust)
	}
	for _, tt := range []struct {
		remote     string
		zone, host int32
	}{
		{"10.0.0.9:4000", 0, 0},      // connector
		{"[fe80::9%en0]:4000", 0, 0}, // link-local connector
		{"10.0.0.50:4000", 0, 1},
		{"[fe80::7%en0]:4000", 1, 0},
	} {
		fh.zoneLookups.Store(0)
		fh.hostLookups.Store(0)
		call(tt.remote)
		if z, h := fh.zoneLookups.Load(), fh.hostLookups.Load(); z != tt.zone || h != tt.host {
			t.Errorf("%s: %d zone and %d host lookups, want %d and %d", tt.remote, z, h, tt.zone, tt.host)
		}
	}
}

// S2: the peer address the server sees always carries the interface NAME,
// so a numeric or wrong-case zone in TUNNEL_CONNECTOR_ADDRS is normalised to
// the name at parse time (it used to be accepted and never match), and a
// zone that names no interface is refused.
func TestParseConnectorPeers_NormalisesTheZone(t *testing.T) {
	withFakeHost(t)
	peers, rejected := parseConnectorPeers("fe80::5%2, fe80::6%EN0, fe80::7%9")
	if len(rejected) != 1 || rejected[0] != (connectorReject{"fe80::7%9", rejectUnknownZone}) {
		t.Fatalf("rejected=%v, want only fe80::7%%9 (no interface 9)", rejected)
	}
	for addr, want := range map[string]bool{
		"[fe80::5%en0]:4000": true,
		"[fe80::5%en1]:4000": false,
		"[fe80::6%en0]:4000": true,
		"[fe80::7%9]:4000":   false,
	} {
		if got := peers.contains(addr); got != want {
			t.Errorf("contains(%q) = %v, want %v", addr, got, want)
		}
	}
}

// The real zone lookup, on the loopback interface every host has: by name,
// by index, and by a wrong-case name all find it; a made-up name does not.
func TestLookupZoneInterface_Loopback(t *testing.T) {
	ifs, err := net.Interfaces()
	if err != nil {
		t.Skip(err)
	}
	var lo *net.Interface
	for i := range ifs {
		if ifs[i].Flags&net.FlagLoopback != 0 {
			lo = &ifs[i]
			break
		}
	}
	if lo == nil {
		t.Skip("no loopback interface")
	}
	for _, zone := range []string{lo.Name, strconv.Itoa(lo.Index), strings.ToUpper(lo.Name)} {
		if strings.ToUpper(lo.Name) == zone && zone != lo.Name {
			if _, err := net.InterfaceByName(zone); err == nil {
				continue // an interface really has that name
			}
		}
		if name, m := resolveZone(zone); m != zoneFound || name != lo.Name {
			t.Errorf("resolveZone(%q) = %q, %v; want %q", zone, name, m, lo.Name)
		}
	}
	if _, m := resolveZone("nosuchif0"); m != zoneUnknown {
		t.Error("resolveZone found an interface that does not exist")
	}
	// The trust path never folds case: a peer's zone is the exact name.
	if up := strings.ToUpper(lo.Name); up != lo.Name {
		if _, err := net.InterfaceByName(up); err != nil {
			if _, err := lookupZoneInterface(up); err == nil {
				t.Errorf("lookupZoneInterface(%q) matched ignoring case", up)
			}
		}
	}
	if ifi, err := lookupZoneInterface(strconv.Itoa(lo.Index)); err != nil || ifi.Name != lo.Name {
		t.Errorf("lookupZoneInterface(index %d) = %v, %v; want %s", lo.Index, ifi, err, lo.Name)
	}
	addrs, err := zoneInterfaceAddrs(lo.Name)
	if err != nil || len(addrs) == 0 {
		t.Fatalf("zoneInterfaceAddrs(%q) = %v, %v; want the loopback addresses", lo.Name, addrs, err)
	}
	for _, a := range addrs {
		if !a.IsLoopback() && !a.IsLinkLocalUnicast() {
			t.Errorf("loopback interface address %s is neither loopback nor link-local", a)
		}
	}
}

// NIT4: an unlisted connector on a link-local address is warned about once
// per /64 PER INTERFACE: fe80::/64 on en0 and on en1 are different links, so
// a connector on en1 is not silenced by one already seen on en0.
func TestWarnUnlistedConnector_LinkLocalPerInterface(t *testing.T) {
	withFreshUnlistedWarnings(t)
	warnUnlistedConnector("[fe80::5%en0]:4000")
	warnUnlistedConnector("[fe80::6%en0]:4000") // same /64, same link
	warnUnlistedConnector("[fe80::5%en1]:4000")
	if n := unlistedConnectors.len(); n != 2 {
		t.Fatalf("%d warnings remembered, want 2 (one per interface)", n)
	}
	a, _ := parseTrustAddr("fe80::5%en1")
	if msg := unlistedConnectorMessage(a, "fe80::/64 on interface en1"); !strings.Contains(msg, "peer fe80::5%en1") || !strings.Contains(msg, "all addresses in fe80::/64 on interface en1") {
		t.Fatalf("message: %s", msg)
	}
}

// N-c: when the unlisted-connector warning is keyed by a /64 it says so.
func TestUnlistedConnectorMessage_NamesThePrefix(t *testing.T) {
	a := netip.MustParseAddr("fd12:3456:789a:1::11")
	if msg := unlistedConnectorMessage(a, "fd12:3456:789a:1::/64"); !strings.Contains(msg, "all addresses in fd12:3456:789a:1::/64") || !strings.Contains(msg, "peer fd12:3456:789a:1::11") {
		t.Fatalf("prefix-keyed message: %s", msg)
	}
	if msg := unlistedConnectorMessage(netip.MustParseAddr("10.0.0.12"), ""); strings.Contains(msg, "addresses in") {
		t.Fatalf("an address-keyed message mentions a prefix: %s", msg)
	}
}

// N-d: the accept handler records the client address through
// requestClientIP, which, unlike c.ClientIP(), is not "" for a zoned
// link-local peer.
func TestRequestClientIP_ZonedPeer(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/x", nil)
	req.RemoteAddr = "[fe80::1%en0]:4000"
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = req
	if got := requestClientIP(c); got != "fe80::1" {
		t.Fatalf("requestClientIP = %q, want fe80::1", got)
	}
}

// withFreshUnlistedWarnings gives the test its own unlisted-connector warning
// set, so the rotations below neither fill nor depend on the package one.
func withFreshUnlistedWarnings(t *testing.T) {
	saved := unlistedConnectors
	unlistedConnectors = newOnceSet(unlistedConnectorWarnCap)
	t.Cleanup(func() { unlistedConnectors = saved })
}

// Round 8 S1: only a /64 or narrower prefix of a global IPv6 address on an
// up, broadcast-capable, non-point-to-point interface counts as on-link.
func TestOnLinkPrefixesOf(t *testing.T) {
	bcast := net.FlagUp | net.FlagBroadcast
	got := onLinkPrefixesOf([]onLinkIface{
		{flags: bcast, addrs: []net.Addr{ipNet(t, "2001:db8:1::2/64"), ipNet(t, "2001:db8:1:9::2/80")}},
		{flags: bcast, addrs: []net.Addr{ipNet(t, "2001:db8:2::2/48")}},                             // too wide
		{flags: net.FlagUp | net.FlagPointToPoint, addrs: []net.Addr{ipNet(t, "2001:db8:3::2/64")}}, // a tunnel
		{flags: net.FlagUp | net.FlagBroadcast | net.FlagPointToPoint, addrs: []net.Addr{ipNet(t, "2001:db8:4::2/64")}},
		{flags: net.FlagUp, addrs: []net.Addr{ipNet(t, "2001:db8:5::2/64")}},        // not broadcast
		{flags: net.FlagBroadcast, addrs: []net.Addr{ipNet(t, "2001:db8:6::2/64")}}, // down
		{flags: bcast, addrs: []net.Addr{ipNet(t, "fd12::2/64"), ipNet(t, "2001:db8:7::2/128"), ipNet(t, "198.51.100.2/24")}},
	})
	want := []netip.Prefix{netip.MustParsePrefix("2001:db8:1::/64"), netip.MustParsePrefix("2001:db8:1:9::/80")}
	if !slices.Equal(got, want) {
		t.Fatalf("onLinkPrefixesOf = %v, want %v", got, want)
	}
}

// Round 8 S1, end to end through isLANAddr: a broadcast /64 is LAN; a /48
// on-link prefix and a point-to-point interface's /64 are not.
func TestIsLANAddr_OnLinkPrefixRules(t *testing.T) {
	withOnLinkIfaces(t,
		onLinkIface{flags: net.FlagUp | net.FlagBroadcast, addrs: []net.Addr{ipNet(t, "2001:db8:1::2/64"), ipNet(t, "2001:db8:2::2/48")}},
		onLinkIface{flags: net.FlagUp | net.FlagPointToPoint, addrs: []net.Addr{ipNet(t, "2001:db8:3::2/64")}},
	)
	for in, want := range map[string]bool{
		"2001:db8:1::50":   true,
		"2001:db8:2:5::50": false,
		"2001:db8:2::50":   false,
		"2001:db8:3::50":   false,
		"2001:db8:9::50":   false,
	} {
		if got := isLANAddr(netip.MustParseAddr(in)); got != want {
			t.Errorf("isLANAddr(%s) = %v, want %v", in, got, want)
		}
	}
}

// Round 8 NIT1: config zones match the exact name first, then a numeric
// index, then (config only) a unique case-insensitive name; two names that
// fold to the zone with neither exact is ambiguous. The trust path never
// folds.
func TestMatchZone(t *testing.T) {
	ifs := []net.Interface{{Name: "eth0", Index: 2}, {Name: "Eth0", Index: 3}, {Name: "wlan0", Index: 4}, {Name: "4", Index: 9}}
	for _, tt := range []struct {
		zone string
		fold bool
		name string
		want zoneMatch
	}{
		{"eth0", true, "eth0", zoneFound},
		{"Eth0", true, "Eth0", zoneFound}, // exact beats folding
		{"ETH0", true, "", zoneAmbiguous},
		{"WLAN0", true, "wlan0", zoneFound},
		{"WLAN0", false, "", zoneUnknown},
		{"2", false, "eth0", zoneFound},
		{"4", false, "4", zoneFound}, // an interface named "4" beats index 4
		{"99", true, "", zoneUnknown},
		{"nosuch", true, "", zoneUnknown},
	} {
		if name, m := matchZone(tt.zone, ifs, tt.fold); name != tt.name || m != tt.want {
			t.Errorf("matchZone(%q, fold=%v) = %q, %v; want %q, %v", tt.zone, tt.fold, name, m, tt.name, tt.want)
		}
	}
}

// Round 8 NIT1: an ambiguous config zone is refused, not guessed.
func TestParseConnectorPeers_AmbiguousZoneIsRefused(t *testing.T) {
	saved := resolveZone
	resolveZone = func(zone string) (string, zoneMatch) {
		return matchZone(zone, []net.Interface{{Name: "eth0", Index: 2}, {Name: "Eth0", Index: 3}}, true)
	}
	t.Cleanup(func() { resolveZone = saved })
	peers, rejected := parseConnectorPeers("fe80::5%ETH0, fe80::6%Eth0")
	if len(rejected) != 1 || rejected[0] != (connectorReject{"fe80::5%ETH0", rejectAmbiguousZone}) {
		t.Fatalf("rejected=%v, want fe80::5%%ETH0 as ambiguous", rejected)
	}
	if !peers.contains("[fe80::6%Eth0]:4000") || peers.contains("[fe80::6%eth0]:4000") {
		t.Fatalf("peers=%v, want fe80::6 on Eth0 only", peers)
	}
}

// Round 8 NIT2: an entry refused because its interface does not exist yet
// becomes trusted once the interface appears, without a restart: the parse
// is retried after connectorRetryAfter. A parse with no unknown-zone refusal
// is never retried. The invite limiter reads the connectors on every
// request, so the new entry applies at once.
func TestConnectorCache_RetriesAnUnknownZone(t *testing.T) {
	fh := withFakeHost(t)
	var cc connectorCache
	t0 := time.Date(2026, 10, 21, 12, 0, 0, 0, time.UTC)
	if peers := cc.get("fe80::5%en5", t0); len(peers) != 0 {
		t.Fatalf("before en5 exists: %v, want none", peers)
	}
	fh.configZones["en5"] = "en5" // the interface comes up
	if peers := cc.get("fe80::5%en5", t0.Add(connectorRetryAfter/2)); len(peers) != 0 {
		t.Fatalf("within the retry window: %v, want the cached refusal", peers)
	}
	peers := cc.get("fe80::5%en5", t0.Add(connectorRetryAfter))
	if !peers.contains("[fe80::5%en5]:4000") {
		t.Fatalf("after the retry window: %v, want fe80::5%%en5 trusted", peers)
	}

	var ok connectorCache
	ok.get("fe80::5%en0", t0)
	before := fh.resolves.Load()
	ok.get("fe80::5%en0", t0.Add(10*connectorRetryAfter))
	if fh.resolves.Load() != before {
		t.Fatal("a parse with nothing refused for an unknown zone was retried")
	}

	keyOf := func(trusted connectorPeers) string {
		req := httptest.NewRequest(http.MethodGet, "/x", nil)
		req.RemoteAddr = "[fe80::5%en5]:4000"
		for k, v := range cfHeaders("203.0.113.44") {
			req.Header.Set(k, v)
		}
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = req
		ip, _ := trustedClientIP(c, clientTrust{isLocalPeer: func(string) bool { return false }, connectors: trusted})
		return ip
	}
	withFreshUnlistedWarnings(t)
	if k := keyOf(nil); k != "fe80::5" {
		t.Fatalf("before the entry is trusted: address %q, want the peer's own", k)
	}
	if k := keyOf(peers); k != "203.0.113.44" {
		t.Fatalf("after: address %q, want the visitor's", k)
	}
}

// setTunnelConnectors sets TUNNEL_CONNECTOR_ADDRS for one test.
func setTunnelConnectors(t *testing.T, csv string) {
	t.Helper()
	prev := config.TunnelConnectorAddrs()
	config.Mutate(func(c *config.Config) { c.TunnelConnectorAddrs = csv })
	t.Cleanup(func() { config.Mutate(func(c *config.Config) { c.TunnelConnectorAddrs = prev }) })
}
