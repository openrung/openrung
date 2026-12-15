// SPDX-License-Identifier: GPL-3.0-or-later

package broker

import (
	"fmt"
	"net"
	"net/http"
	"strings"

	"openrung/internal/relay"
	"openrung/internal/relayhub"
)

// HubRegistration binds one broker bearer to one hub listener range.
type HubRegistration struct {
	token string
	hubRange
}

type hubRange struct {
	host        string
	first, last int
}

func (h hubRange) matchesHost(host string) bool {
	// A local IPv6 zone does not change the reserved public address.
	host, _, _ = strings.Cut(host, "%")
	return strings.EqualFold(host, h.host) || sameIPAddress(host, h.host)
}

// ParseHubRegistrations reads comma-separated host:start-end=token entries.
// Configuration errors identify entries by index and never echo token material.
func ParseHubRegistrations(raw string, reserved ...string) ([]HubRegistration, error) {
	if raw == "" {
		return nil, nil
	}
	var hubs []HubRegistration
	for i, entry := range strings.Split(raw, ",") {
		endpoint, token, ok := strings.Cut(strings.TrimSpace(entry), "=")
		host, ports, err := net.SplitHostPort(endpoint)
		if !ok || err != nil || !validEndpointHost(host) || strings.Contains(host, "%") {
			return nil, fmt.Errorf("entry %d requires host:start-end=token", i+1)
		}
		first, last, err := relayhub.ParsePortRange(ports)
		if err != nil || first < 1 || last > 65535 || first > last {
			return nil, fmt.Errorf("invalid port range in entry %d", i+1)
		}
		if token == "" || strings.IndexFunc(token, func(r rune) bool { return r < '!' || r > '~' }) >= 0 {
			return nil, fmt.Errorf("invalid token in entry %d", i+1)
		}
		for _, other := range reserved {
			if token == other {
				return nil, fmt.Errorf("entry %d must use a separate hub credential", i+1)
			}
		}
		for _, other := range hubs {
			if token == other.token {
				return nil, fmt.Errorf("duplicate hub credential in entry %d", i+1)
			}
			if first <= other.last && last >= other.first && other.matchesHost(host) {
				return nil, fmt.Errorf("overlapping hub port range in entry %d", i+1)
			}
		}
		hubs = append(hubs, HubRegistration{token: token, hubRange: hubRange{host, first, last}})
	}
	return hubs, nil
}

// registrationAuth carries only the permissions needed by the stores.
// Empty transport preserves the shared registration mode. In scoped mode
// direct credentials and hub credentials authorize separate transports.
type registrationAuth struct {
	maxClass, transport string
	hubRange
	reserved []hubRange
}

func (a registrationAuth) allows(transport, host string, port int) bool {
	if a.transport == "" {
		return true
	}
	if a.transport != normalizeTransport(transport) {
		return false
	}
	if a.transport == relay.TransportTunnel {
		return host == a.host && port >= a.first && port <= a.last
	}
	for _, h := range a.reserved {
		if port >= h.first && port <= h.last && h.matchesHost(host) {
			return false
		}
	}
	return true
}

func registrationCredential(r *http.Request, cfg Config) (registrationAuth, bool) {
	var auth registrationAuth
	if len(cfg.HubRegistrations) > 0 {
		for _, hub := range cfg.HubRegistrations {
			if bearerMatches(r, hub.token) {
				return registrationAuth{
					maxClass: relay.NodeClassVolunteer, transport: relay.TransportTunnel, hubRange: hub.hubRange,
				}, true
			}
		}
		auth.transport = relay.TransportDirect
		auth.reserved = make([]hubRange, 0, len(cfg.HubRegistrations))
		for _, hub := range cfg.HubRegistrations {
			auth.reserved = append(auth.reserved, hub.hubRange)
		}
	}
	// Check privileged credentials before the anonymous volunteer fallback.
	if bearerMatches(r, cfg.FoundationToken) {
		auth.maxClass = relay.NodeClassFoundation
		return auth, true
	}
	auth.maxClass = relay.NodeClassVolunteer
	return auth, authorized(r, cfg.RegistrationToken)
}
