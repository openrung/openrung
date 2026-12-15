// SPDX-License-Identifier: MPL-2.0

package punchcore

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// ValidHubOrigin checks a directory-supplied coordinator against the hub's
// advertised host. An omitted origin uses the same host on the legacy port.
// DNS answers are checked separately at connect time by HubTransport.
func ValidHubOrigin(endpoint, publicHost string) bool {
	if addr, err := netip.ParseAddr(publicHost); err == nil {
		if !publicHubAddress(addr) {
			return false
		}
	} else if !validHubName(publicHost) {
		return false
	}
	if endpoint == "" {
		return true
	}

	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return false
	}
	// Compare the entire origin so userinfo, paths, escaped separators,
	// queries and fragments (including empty ones) cannot change the URL.
	authority := publicHost
	if port := u.Port(); port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return false
		}
		authority = net.JoinHostPort(publicHost, port)
	} else if strings.Contains(publicHost, ":") {
		authority = "[" + publicHost + "]"
	}
	origin := strings.TrimSuffix(endpoint, "/")
	want := u.Scheme + "://" + authority
	return len(origin) == len(want) && strings.EqualFold(origin, want)
}

func validHubName(host string) bool {
	if len(host) > 253 || !strings.Contains(host, ".") {
		return false
	}
	labels := strings.Split(host, ".")
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	// Exclude noncanonical numeric addresses accepted by some resolvers.
	suffix := strings.ToLower(labels[len(labels)-1])
	return suffix != "localhost" && suffix != "local" && suffix != "internal" &&
		strings.ContainsAny(suffix, "abcdefghijklmnopqrstuvwxyz")
}

var specialHubRanges = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2001::/32"), // Teredo
	netip.MustParsePrefix("2002::/16"), // 6to4
}

var globalIPv6 = netip.MustParsePrefix("2000::/3")

// nat64 is the well-known prefix an IPv6-only network uses to reach an IPv4
// host; the address that matters is the IPv4 one in its last four bytes.
var nat64 = netip.MustParsePrefix("64:ff9b::/96")

func publicHubAddress(addr netip.Addr) bool {
	if nat64.Contains(addr) {
		b := addr.As16()
		addr = netip.AddrFrom4([4]byte(b[12:]))
	}
	if addr.Zone() != "" || !addr.IsGlobalUnicast() || addr.IsPrivate() ||
		(addr.Is6() && !globalIPv6.Contains(addr)) {
		return false
	}
	for _, prefix := range specialHubRanges {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}

// HubTransport checks the resolved address of each TCP socket before connect.
// The host's resolver and socket protection still apply. ControlContext
// avoids a second DNS lookup between validation and the actual dial.
func HubTransport(dialer net.Dialer) *http.Transport {
	control := dialer.ControlContext
	dialer.ControlContext = func(ctx context.Context, network, address string, conn syscall.RawConn) error {
		ap, err := netip.ParseAddrPort(address)
		if err != nil || !publicHubAddress(ap.Addr()) {
			return errors.New("punch coordinator requires a public address")
		}
		if control != nil {
			return control(ctx, network, address, conn)
		}
		if dialer.Control != nil {
			return dialer.Control(network, address, conn)
		}
		return nil
	}
	return &http.Transport{DialContext: dialer.DialContext, IdleConnTimeout: 30 * time.Second}
}
