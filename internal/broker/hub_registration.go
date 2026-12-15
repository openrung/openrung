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
	auth  registrationAuth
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
			a := other.auth
			if (strings.EqualFold(host, a.host) || sameIPAddress(host, a.host)) && first <= a.last && last >= a.first {
				return nil, fmt.Errorf("overlapping hub port range in entry %d", i+1)
			}
		}
		hubs = append(hubs, HubRegistration{token: token, auth: registrationAuth{
			maxClass: relay.NodeClassVolunteer, transport: relay.TransportTunnel,
			host: host, first: first, last: last,
		}})
	}
	return hubs, nil
}

// registrationAuth carries only the permissions needed by the stores.
// Empty transport preserves the shared registration mode. In scoped mode
// direct credentials and hub credentials authorize separate transports.
type registrationAuth struct {
	maxClass, transport string
	host                string
	first, last         int
}

func (a registrationAuth) allows(transport, host string, port int) bool {
	if a.transport == "" {
		return true
	}
	if a.transport != normalizeTransport(transport) {
		return false
	}
	return a.transport != relay.TransportTunnel || (host == a.host && port >= a.first && port <= a.last)
}

func registrationCredential(r *http.Request, cfg Config) (registrationAuth, bool) {
	var auth registrationAuth
	if len(cfg.HubRegistrations) > 0 {
		for _, hub := range cfg.HubRegistrations {
			if bearerMatches(r, hub.token) {
				return hub.auth, true
			}
		}
		auth.transport = relay.TransportDirect
	}
	// Check privileged credentials before the anonymous volunteer fallback.
	if bearerMatches(r, cfg.FoundationToken) {
		auth.maxClass = relay.NodeClassFoundation
		return auth, true
	}
	auth.maxClass = relay.NodeClassVolunteer
	return auth, authorized(r, cfg.RegistrationToken)
}
