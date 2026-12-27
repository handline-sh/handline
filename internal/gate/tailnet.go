package gate

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/handline-sh/handline/internal/state"

	"tailscale.com/client/local"
)

// Tailnet answers "who is this computer?" and "who is behind this address?".
// Behind an interface so that the tests need no Tailscale.
type Tailnet interface {
	Self(ctx context.Context) (Self, error)
	WhoIs(ctx context.Context, ip netip.Addr) (Peer, error)
}

// ErrPeerNotFound is Tailscale's clear answer that no node has the address.
var ErrPeerNotFound = errors.New("no node has this address")

// ErrNotRunning is Tailscale's answer while it is not connected.
var ErrNotRunning = errors.New("tailscale is not running")

// LocalTailnet asks the Tailscale on this computer through its LocalAPI.
// With the Mac App Store app, the library finds the API's port and token
// with lsof in the app's group container, as the tailscale CLI does; that
// costs two lsof runs per question, hence CachedTailnet.
type LocalTailnet struct {
	lc local.Client
}

func (t *LocalTailnet) Self(ctx context.Context) (Self, error) {
	st, err := t.lc.StatusWithoutPeers(ctx)
	if err != nil {
		return Self{}, err
	}
	if st.BackendState != "Running" || st.Self == nil {
		return Self{}, ErrNotRunning
	}
	s := Self{
		UserID: int64(st.Self.UserID),
		NodeID: string(st.Self.ID),
		Tagged: st.Self.Tags != nil && st.Self.Tags.Len() > 0,
		IPs:    st.Self.TailscaleIPs,
		Name:   SelfName(st.Self.HostName, st.Self.DNSName),
	}
	return s, nil
}

// SelfName is this computer's name as the app lists it: its host name
// ("Alex's MacBook Pro"), else the first label of its DNS name, cleaned
// as the names of devices are. `handline up` and `handline status` both say it.
func SelfName(hostName, dnsName string) string {
	if n := state.CleanName(hostName); n != "" {
		return n
	}
	label, _, _ := strings.Cut(dnsName, ".")
	return state.CleanName(label)
}

func (t *LocalTailnet) WhoIs(ctx context.Context, ip netip.Addr) (Peer, error) {
	// A bare IP, without the port: with a port, tailscaled also searches
	// the connections it proxies itself, which map local addresses to
	// peers. A tailnet address belongs to one node and needs none of that.
	w, err := t.lc.WhoIs(ctx, ip.String())
	if errors.Is(err, local.ErrPeerNotFound) {
		return Peer{}, ErrPeerNotFound
	}
	if err != nil {
		return Peer{}, err
	}
	if w.Node == nil || w.UserProfile == nil {
		return Peer{}, errors.New("incomplete whois answer")
	}
	name := w.Node.ComputedName
	if name == "" {
		name, _, _ = strings.Cut(w.Node.Name, ".")
	}
	if name == "" && w.Node.Hostinfo.Valid() {
		name = w.Node.Hostinfo.Hostname()
	}
	return Peer{
		UserID: int64(w.Node.User),
		NodeID: string(w.Node.StableID),
		Tagged: w.Node.IsTagged(),
		Shared: w.Node.Sharer != 0,
		Name:   name,
	}, nil
}

// LookupTTL is the longest an answer from Tailscale is used.
const LookupTTL = 5 * time.Second

// CachedTailnet keeps answers for a short while. A tailnet address stays
// with its node, and the answers only change when someone edits the
// tailnet, so the window only delays such an edit. Failures are not kept:
// the next request asks again.
type CachedTailnet struct {
	next Tailnet
	ttl  time.Duration
	now  func() time.Time

	mu      sync.Mutex
	self    Self
	selfAt  time.Time
	peers   map[netip.Addr]Peer
	peersAt map[netip.Addr]time.Time
}

// NewCachedTailnet keeps next's answers for ttl, LookupTTL at most.
func NewCachedTailnet(next Tailnet, ttl time.Duration) *CachedTailnet {
	return &CachedTailnet{
		next:    next,
		ttl:     min(ttl, LookupTTL),
		now:     time.Now,
		peers:   map[netip.Addr]Peer{},
		peersAt: map[netip.Addr]time.Time{},
	}
}

func (c *CachedTailnet) Self(ctx context.Context) (Self, error) {
	c.mu.Lock()
	if !c.selfAt.IsZero() && c.now().Sub(c.selfAt) < c.ttl {
		s := c.self
		c.mu.Unlock()
		return s, nil
	}
	c.mu.Unlock()
	s, err := c.next.Self(ctx)
	if err != nil {
		return Self{}, err
	}
	c.mu.Lock()
	c.self, c.selfAt = s, c.now()
	c.mu.Unlock()
	return s, nil
}

func (c *CachedTailnet) WhoIs(ctx context.Context, ip netip.Addr) (Peer, error) {
	c.mu.Lock()
	if at, ok := c.peersAt[ip]; ok && c.now().Sub(at) < c.ttl {
		p := c.peers[ip]
		c.mu.Unlock()
		return p, nil
	}
	c.mu.Unlock()
	p, err := c.next.WhoIs(ctx, ip)
	if err != nil {
		return Peer{}, err
	}
	c.mu.Lock()
	now := c.now()
	// Few nodes ever connect; drop stale entries so the map cannot grow.
	for k, at := range c.peersAt {
		if now.Sub(at) >= c.ttl {
			delete(c.peersAt, k)
			delete(c.peers, k)
		}
	}
	c.peers[ip], c.peersAt[ip] = p, now
	c.mu.Unlock()
	return p, nil
}
