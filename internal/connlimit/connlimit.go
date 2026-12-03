// SPDX-License-Identifier: GPL-3.0-or-later

// Package connlimit caps how many connections one client may hold open at
// once. It stores a counter per client address and nothing else.
package connlimit

import (
	"net"
	"net/netip"
	"sync"
)

// DefaultMaxPerClient is the default cap on one client's concurrent
// connections. Each proxied TCP stream or UDP association is one connection.
const DefaultMaxPerClient = 128

// Limiter caps concurrent connections per client. A client is an IPv4 address
// or an IPv6 /64. The zero value and a nil Limiter admit everything.
type Limiter struct {
	// Max is the per-client cap; zero or negative means no cap.
	Max int
	// CountLocal also caps loopback, private and link-local sources. Those are
	// a NAT or proxy in front of the listener rather than one client, so they
	// are exempt by default.
	CountLocal bool

	mu     sync.Mutex
	counts map[netip.Addr]int
}

// Acquire reserves a slot for the client at addr. When ok, the caller must
// call release exactly once when the connection ends.
func (l *Limiter) Acquire(addr net.Addr) (release func(), ok bool) {
	if l == nil || l.Max <= 0 {
		return func() {}, true
	}
	key, limited := l.key(addr)
	if !limited {
		return func() {}, true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.counts[key] >= l.Max {
		return nil, false
	}
	if l.counts == nil {
		l.counts = make(map[netip.Addr]int)
	}
	l.counts[key]++
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.counts[key] <= 1 {
			delete(l.counts, key)
		} else {
			l.counts[key]--
		}
	}, true
}

func (l *Limiter) key(addr net.Addr) (netip.Addr, bool) {
	var ip netip.Addr
	switch a := addr.(type) {
	case *net.TCPAddr:
		ip = a.AddrPort().Addr()
	case *net.UDPAddr:
		ip = a.AddrPort().Addr()
	default:
		return netip.Addr{}, false
	}
	ip = ip.Unmap().WithZone("")
	if !ip.IsValid() {
		return netip.Addr{}, false
	}
	if !l.CountLocal && (ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()) {
		return netip.Addr{}, false
	}
	if ip.Is6() {
		ip = netip.PrefixFrom(ip, 64).Masked().Addr()
	}
	return ip, true
}
