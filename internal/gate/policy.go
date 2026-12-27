package gate

import (
	"errors"
	"net/http"
	"net/netip"
	"strings"
)

// reason says why a request is refused. The empty reason lets it through.
// Reasons go to the log only; the client sees a bare 403, or for
// refuseNotApproved the needs_approval answer.
type reason string

const (
	allow reason = ""

	// The request line: "OPTIONS *", absolute-form and CONNECT's
	// authority-form have no path of ours.
	refuseTarget reason = "request-target"

	// Who is asking (docs/host-service.md, rules 1 and 2).
	refuseNoSource   reason = "no-source"   // no usable source address
	refuseSelf       reason = "self"        // this computer itself
	refuseNotTailnet reason = "not-tailnet" // source outside Tailscale's ranges
	refuseSelfLookup reason = "self-lookup" // could not ask Tailscale about this computer
	refuseSelfTagged reason = "self-tagged" // this computer is tagged: it has no owner to match
	refuseLookup     reason = "lookup"      // asking Tailscale about the peer failed
	refuseUnknown    reason = "unknown-peer"
	refuseTagged     reason = "tagged"
	refuseShared     reason = "shared" // a node shared in from another tailnet
	refuseOtherUser  reason = "other-user"

	// What is asked (rules 3 and 4).
	refuseClientHeader reason = "client-header"
	refuseHost         reason = "host"
	refuseOrigin       reason = "origin"
	refuseFetchSite    reason = "fetch-site"

	// Rule 5: the node is not approved on this computer.
	refuseNotApproved reason = "not-approved"
)

// Self is what Tailscale says about this computer.
type Self struct {
	UserID int64
	NodeID string
	Tagged bool
	IPs    []netip.Addr
	Name   string
}

// Label is this computer's name under localhost in the app: its stable
// node ID in lower case.
func (s Self) Label() string { return strings.ToLower(s.NodeID) }

// Peer is what Tailscale says about the node behind a source address.
type Peer struct {
	UserID int64
	NodeID string
	Tagged bool
	Shared bool
	// Name is for people: the waiting list shows it. Never logged.
	Name string
}

// facts is everything the policy looks at, gathered before it runs so that
// the decision itself is a pure function.
type facts struct {
	// Target is the request-target as sent (http.Request.RequestURI).
	Target string
	// Source is the connecting node's address, the TCP peer.
	Source netip.Addr

	Self    Self
	SelfErr error
	// Peer is nil when the lookup was not made (the source was refused
	// before) or failed (PeerErr).
	Peer    *Peer
	PeerErr error

	// Header is the request's headers as received; Host is the authority
	// the client asked for.
	Header http.Header
	Host   string

	// Approved is whether Peer is approved on this computer; looked at
	// only once everything else has passed.
	Approved bool
}

// needsPeer reports whether the source passes the checks that need no
// lookup, so that the caller asks Tailscale only then.
func needsPeer(f facts) bool {
	return sourceReason(f) == allow
}

// sourceReason runs the checks on the request line and the source address
// alone.
func sourceReason(f facts) reason {
	if !strings.HasPrefix(f.Target, "/") {
		return refuseTarget
	}
	src := f.Source.Unmap()
	switch {
	case !src.IsValid():
		return refuseNoSource
	case f.SelfErr != nil:
		return refuseSelfLookup
	case src.IsLoopback() || src.IsUnspecified():
		return refuseSelf
	}
	for _, ip := range f.Self.IPs {
		if ip.Unmap() == src {
			return refuseSelf
		}
	}
	if !isTailscaleIP(src) {
		return refuseNotTailnet
	}
	if f.Self.Tagged || f.Self.UserID == 0 || f.Self.NodeID == "" {
		return refuseSelfTagged
	}
	return allow
}

// peerReason runs rule 1 and 2 on what Tailscale said about the peer. It
// is also what decides, for something open, whether a later answer is a
// clear "no".
func peerReason(self Self, p *Peer, err error) reason {
	switch {
	case errors.Is(err, ErrPeerNotFound):
		return refuseUnknown
	case err != nil || p == nil:
		return refuseLookup
	case p.NodeID == "":
		return refuseLookup
	case p.NodeID == self.NodeID:
		return refuseSelf
	case p.Tagged:
		return refuseTagged
	case p.Shared:
		return refuseShared
	case p.UserID != self.UserID:
		return refuseOtherUser
	}
	return allow
}

// identityReason is rules 1 to 4 (the ones answered with a bare 403).
func identityReason(f facts) reason {
	if r := sourceReason(f); r != allow {
		return r
	}
	if r := peerReason(f.Self, f.Peer, f.PeerErr); r != allow {
		return r
	}
	if !clientHeaderOK(f.Header) {
		return refuseClientHeader
	}
	if !hostOK(f.Host, f.Self.Label()) {
		return refuseHost
	}
	switch o := f.Header["Origin"]; {
	case o == nil:
	case len(o) != 1 || o[0] != "http://"+f.Host:
		return refuseOrigin
	}
	switch s := f.Header["Sec-Fetch-Site"]; {
	case s == nil:
	case len(s) != 1 || (s[0] != "same-origin" && s[0] != "none"):
		return refuseFetchSite
	}
	return allow
}

// decide applies docs/host-service.md to one request.
func decide(f facts) reason {
	if r := identityReason(f); r != allow {
		return r
	}
	if !f.Approved {
		return refuseNotApproved
	}
	return allow
}

// clientHeader is set by the app's forwarder, on everything it passes on.
const clientHeader = "X-IDE-Client"

// clientHeaderOK wants exactly one X-IDE-Client: 1, under that name. Go
// files a header under its canonical form, so case does not matter, but
// a spelling with '_' for '-' is filed apart: some servers read it as the
// same header, so its presence is a refusal, never a second chance.
func clientHeaderOK(h http.Header) bool {
	canonical := http.CanonicalHeaderKey(clientHeader)
	for k := range h {
		if k != canonical && sameHeader(k, clientHeader) {
			return false
		}
	}
	v := h[canonical]
	return len(v) == 1 && v[0] == "1"
}

// isIdentityHeader reports whether a header names a user or a source:
// the ones Tailscale Serve sets (Tailscale-User-Login and the rest of
// Tailscale-*), the usual proxy ones, and the client header. None comes
// from the gate, so whatever a client sent is removed before a request is
// passed on. It goes by the name's shape, not a list, since new ones
// appear, and in every spelling a server behind may read as the same: any
// case, '_' for '-'.
func isIdentityHeader(k string) bool {
	n := strings.ToLower(strings.ReplaceAll(k, "_", "-"))
	return strings.HasPrefix(n, "tailscale-") || strings.HasPrefix(n, "x-forwarded-") ||
		n == "forwarded" || n == "x-real-ip" || n == strings.ToLower(clientHeader)
}

func sameHeader(k, name string) bool {
	return strings.EqualFold(strings.ReplaceAll(k, "_", "-"), name)
}

// hostOK reports whether host is "<label>.localhost", with or without
// ":80". Anything else may be a DNS name a web page's attacker controls
// and points at this computer, or another computer's name in the app.
func hostOK(host, label string) bool {
	if label == "" {
		return false
	}
	want := label + ".localhost"
	return host == want || host == want+":80"
}

var (
	tailnetV4 = netip.MustParsePrefix("100.64.0.0/10")
	tailnetV6 = netip.MustParsePrefix("fd7a:115c:a1e0::/48")
)

// isTailscaleIP is the range Tailscale hands node addresses out of. The
// lookup decides; this only keeps other addresses from being looked up.
func isTailscaleIP(ip netip.Addr) bool {
	return tailnetV4.Contains(ip) || tailnetV6.Contains(ip)
}
