package gate

import (
	"errors"
	"net/http"
	"net/netip"
	"testing"
)

var (
	selfIP  = netip.MustParseAddr("100.64.0.1")
	selfIP6 = netip.MustParseAddr("fd7a:115c:a1e0::1")
	phoneIP = netip.MustParseAddr("100.64.0.2")
	me      = Self{UserID: 7, NodeID: "nSELFcntrl", IPs: []netip.Addr{selfIP, selfIP6}, Name: "mac"}
	phone   = Peer{UserID: 7, NodeID: "nPHONE", Name: "Alex's iPhone"}
	// host is what the app's web view and URLSession send for this
	// computer: its stable node ID in lower case, under localhost.
	host = "nselfcntrl.localhost"
)

// good is a request every check lets through; each case changes one thing.
func good() facts {
	p := phone
	return facts{
		Target: "/static/main.js?v=1",
		Source: phoneIP,
		Self:   me,
		Peer:   &p,
		Header: http.Header{
			"X-Ide-Client":   {"1"},
			"Origin":         {"http://" + host},
			"Sec-Fetch-Site": {"same-origin"},
		},
		Host:     host,
		Approved: true,
	}
}

func TestDecide(t *testing.T) {
	tests := []struct {
		name   string
		change func(*facts)
		want   reason
	}{
		{"allowed", func(f *facts) {}, allow},
		{"allowed without origin", func(f *facts) { f.Header.Del("Origin") }, allow},
		{"allowed without fetch site", func(f *facts) { f.Header.Del("Sec-Fetch-Site") }, allow},
		{"allowed with fetch site none", func(f *facts) { f.Header.Set("Sec-Fetch-Site", "none") }, allow},
		{"allowed with :80", func(f *facts) { f.Host = host + ":80"; f.Header.Set("Origin", "http://"+host+":80") }, allow},
		{"allowed from IPv6 tailnet address", func(f *facts) { f.Source = netip.MustParseAddr("fd7a:115c:a1e0::2") }, allow},
		{"allowed from v4-mapped address", func(f *facts) { f.Source = netip.MustParseAddr("::ffff:100.64.0.2") }, allow},

		// The request line.
		{"OPTIONS *", func(f *facts) { f.Target = "*" }, refuseTarget},
		{"absolute form", func(f *facts) { f.Target = "http://" + host + "/" }, refuseTarget},
		{"authority form", func(f *facts) { f.Target = host + ":80" }, refuseTarget},
		{"empty target", func(f *facts) { f.Target = "" }, refuseTarget},

		// Rule 1 and 2: same Tailscale user, not tagged, not shared in.
		{"other user", func(f *facts) { f.Peer.UserID = 8 }, refuseOtherUser},
		{"tagged peer", func(f *facts) { f.Peer.Tagged = true }, refuseTagged},
		{"shared-in node", func(f *facts) { f.Peer.Shared = true }, refuseShared},
		{"whois error", func(f *facts) { f.Peer = nil; f.PeerErr = errors.New("connection refused") }, refuseLookup},
		{"whois not found", func(f *facts) { f.Peer = nil; f.PeerErr = ErrPeerNotFound }, refuseUnknown},
		{"whois not made", func(f *facts) { f.Peer = nil }, refuseLookup},
		{"whois without node ID", func(f *facts) { f.Peer.NodeID = "" }, refuseLookup},
		{"self lookup error", func(f *facts) { f.Self = Self{}; f.SelfErr = errors.New("not running") }, refuseSelfLookup},
		{"this computer is tagged", func(f *facts) { f.Self.Tagged = true }, refuseSelfTagged},
		{"this computer has no user", func(f *facts) { f.Self.UserID = 0; f.Peer.UserID = 0 }, refuseSelfTagged},
		{"this computer has no node ID", func(f *facts) { f.Self.NodeID = "" }, refuseSelfTagged},
		{"no source", func(f *facts) { f.Source = netip.Addr{} }, refuseNoSource},
		{"LAN source", func(f *facts) { f.Source = netip.MustParseAddr("192.168.1.20") }, refuseNotTailnet},
		{"public source", func(f *facts) { f.Source = netip.MustParseAddr("8.8.8.8") }, refuseNotTailnet},
		{"own tailnet address", func(f *facts) { f.Source = selfIP }, refuseSelf},
		{"own IPv6 tailnet address", func(f *facts) { f.Source = selfIP6 }, refuseSelf},
		{"own address v4-mapped", func(f *facts) { f.Source = netip.MustParseAddr("::ffff:100.64.0.1") }, refuseSelf},
		{"loopback", func(f *facts) { f.Source = netip.MustParseAddr("127.0.0.1") }, refuseSelf},
		{"IPv6 loopback", func(f *facts) { f.Source = netip.IPv6Loopback() }, refuseSelf},
		{"whois names this node", func(f *facts) { f.Peer.NodeID = me.NodeID }, refuseSelf},

		// Rule 3: the app's header, exactly once, in its one spelling.
		{"no client header", func(f *facts) { f.Header.Del("X-Ide-Client") }, refuseClientHeader},
		{"client header 0", func(f *facts) { f.Header.Set("X-Ide-Client", "0") }, refuseClientHeader},
		{"client header empty", func(f *facts) { f.Header.Set("X-Ide-Client", "") }, refuseClientHeader},
		{"client header twice", func(f *facts) { f.Header.Add("X-Ide-Client", "1") }, refuseClientHeader},
		{"client header only with underscores", func(f *facts) {
			f.Header.Del("X-Ide-Client")
			f.Header["X_ide_client"] = []string{"1"}
		}, refuseClientHeader},
		{"client header in another spelling too", func(f *facts) { f.Header["X_ide_client"] = []string{"1"} }, refuseClientHeader},
		{"client header half underscored", func(f *facts) { f.Header["X-Ide_client"] = []string{"1"} }, refuseClientHeader},

		// Rule 4: Host, Origin, Sec-Fetch-Site.
		{"plain localhost", func(f *facts) { f.Host = "localhost"; f.Header.Del("Origin") }, refuseHost},
		{"localhost with a port", func(f *facts) { f.Host = "localhost:8791"; f.Header.Del("Origin") }, refuseHost},
		{"another computer's label", func(f *facts) { f.Host = "nother.localhost"; f.Header.Del("Origin") }, refuseHost},
		{"label in upper case", func(f *facts) { f.Host = "nSELFcntrl.localhost"; f.Header.Del("Origin") }, refuseHost},
		{"label, other port", func(f *facts) { f.Host = host + ":8080"; f.Header.Del("Origin") }, refuseHost},
		{"label, empty port", func(f *facts) { f.Host = host + ":"; f.Header.Del("Origin") }, refuseHost},
		{"label as a subdomain elsewhere", func(f *facts) { f.Host = host + ".evil.example"; f.Header.Del("Origin") }, refuseHost},
		{"subdomain of the label", func(f *facts) { f.Host = "x." + host; f.Header.Del("Origin") }, refuseHost},
		{"tailnet address as host", func(f *facts) { f.Host = "100.64.0.1:8790"; f.Header.Del("Origin") }, refuseHost},
		{"rebinding name", func(f *facts) { f.Host = "evil.example"; f.Header.Set("Origin", "http://evil.example") }, refuseHost},
		{"empty host", func(f *facts) { f.Host = ""; f.Header.Del("Origin") }, refuseHost},
		{"trailing dot", func(f *facts) { f.Host = host + "."; f.Header.Del("Origin") }, refuseHost},
		{"origin other site", func(f *facts) { f.Header.Set("Origin", "http://evil.example") }, refuseOrigin},
		{"origin other computer", func(f *facts) { f.Header.Set("Origin", "http://nother.localhost") }, refuseOrigin},
		{"origin with :80 when Host has none", func(f *facts) { f.Header.Set("Origin", "http://"+host+":80") }, refuseOrigin},
		{"origin https", func(f *facts) { f.Header.Set("Origin", "https://"+host) }, refuseOrigin},
		{"origin null", func(f *facts) { f.Header.Set("Origin", "null") }, refuseOrigin},
		{"origin empty", func(f *facts) { f.Header.Set("Origin", "") }, refuseOrigin},
		{"origin twice", func(f *facts) { f.Header.Add("Origin", "http://"+host) }, refuseOrigin},
		{"origin with path", func(f *facts) { f.Header.Set("Origin", "http://"+host+"/") }, refuseOrigin},
		{"fetch site cross-site", func(f *facts) { f.Header.Set("Sec-Fetch-Site", "cross-site") }, refuseFetchSite},
		{"fetch site same-site", func(f *facts) { f.Header.Set("Sec-Fetch-Site", "same-site") }, refuseFetchSite},
		{"fetch site empty", func(f *facts) { f.Header.Set("Sec-Fetch-Site", "") }, refuseFetchSite},
		{"fetch site twice", func(f *facts) { f.Header.Add("Sec-Fetch-Site", "same-origin") }, refuseFetchSite},

		// Rule 5: approved on this computer, looked at last.
		{"not approved", func(f *facts) { f.Approved = false }, refuseNotApproved},
		{"not approved and the wrong host", func(f *facts) { f.Approved = false; f.Host = "localhost"; f.Header.Del("Origin") }, refuseHost},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := good()
			tc.change(&f)
			if got := decide(f); got != tc.want {
				t.Errorf("decide = %q, want %q", got, tc.want)
			}
		})
	}
}

// The lookup happens only for sources that could pass.
func TestNeedsPeer(t *testing.T) {
	for _, tc := range []struct {
		src  string
		want bool
	}{
		{"100.64.0.2", true},
		{"100.64.0.1", false},
		{"127.0.0.1", false},
		{"192.168.1.20", false},
	} {
		f := good()
		f.Source = netip.MustParseAddr(tc.src)
		if got := needsPeer(f); got != tc.want {
			t.Errorf("needsPeer(%s) = %v, want %v", tc.src, got, tc.want)
		}
	}
	f := good()
	f.Target = "*"
	if needsPeer(f) {
		t.Error("OPTIONS * was looked up")
	}
}

// Identity headers go by their name's shape, in any spelling, including
// names no list holds.
func TestIsIdentityHeader(t *testing.T) {
	for _, k := range []string{
		"X-Ide-Client", "X_ide_client", "X_IDE_CLIENT",
		"Tailscale-User-Login", "Tailscale-Something-New", "TAILSCALE_FUTURE", "tailscale-",
		"X-Forwarded-For", "X-Forwarded-Port", "X_Forwarded_Prefix", "x-forwarded-whatever",
		"Forwarded", "FORWARDED", "X-Real-Ip", "X_REAL_IP",
	} {
		if !isIdentityHeader(k) {
			t.Errorf("%s kept", k)
		}
	}
	for _, k := range []string{"X-Ide-Clients", "Cookie", "Tailscale", "Xtailscale-User", "X-Forwarded", "Forwarded-For", "X-Real-Ip-Too", "Origin", "Sec-Fetch-Site"} {
		if isIdentityHeader(k) {
			t.Errorf("%s removed", k)
		}
	}
}
