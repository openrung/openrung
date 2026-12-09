// SPDX-License-Identifier: MPL-2.0

package sdkcore

import (
	"fmt"
	"net/netip"
	"strings"
)

// hostSet is the application's declared hosts: the only destinations that may
// ever be carried through a relay. A pattern is an exact hostname, or
// "*.suffix" for every name below suffix (the suffix itself is not included;
// declare it separately).
type hostSet struct {
	exact    map[string]struct{}
	suffixes []string // each with its leading dot: ".example.org"
}

// parseHosts validates the declared patterns. It is strict on purpose: a
// pattern that silently matched nothing would leave a host undeclared, and
// one that matched too much would send traffic through a relay that the
// application never asked to send there.
func parseHosts(patterns []string) (*hostSet, error) {
	set := &hostSet{exact: make(map[string]struct{})}
	for _, raw := range patterns {
		pattern := normalizeHost(raw)
		if pattern == "" {
			return nil, fmt.Errorf("declared host %q is empty", raw)
		}
		if suffix, wildcard := strings.CutPrefix(pattern, "*."); wildcard {
			if err := validHostname(suffix); err != nil {
				return nil, fmt.Errorf("declared host %q: %w", raw, err)
			}
			if !strings.Contains(suffix, ".") {
				return nil, fmt.Errorf("declared host %q would match a whole top-level domain", raw)
			}
			set.suffixes = append(set.suffixes, "."+suffix)
			continue
		}
		if err := validHostname(pattern); err != nil {
			return nil, fmt.Errorf("declared host %q: %w", raw, err)
		}
		set.exact[pattern] = struct{}{}
	}
	return set, nil
}

// match reports whether host is declared. An IP address never is: patterns
// are names, and a relay is given the name so that it resolves it itself.
func (h *hostSet) match(host string) bool {
	if h == nil {
		return false
	}
	host = normalizeHost(host)
	if _, ok := h.exact[host]; ok {
		return true
	}
	for _, suffix := range h.suffixes {
		if len(host) > len(suffix) && strings.HasSuffix(host, suffix) {
			return true
		}
	}
	return false
}

func (h *hostSet) empty() bool {
	return h == nil || (len(h.exact) == 0 && len(h.suffixes) == 0)
}

// normalizeHost lower-cases a hostname and drops the root dot.
func normalizeHost(host string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
}

func validHostname(name string) error {
	if name == "" || len(name) > 253 {
		return fmt.Errorf("not a hostname")
	}
	if _, err := netip.ParseAddr(name); err == nil {
		return fmt.Errorf("an IP address cannot be declared, only a hostname")
	}
	for _, label := range strings.Split(name, ".") {
		if label == "" || len(label) > 63 {
			return fmt.Errorf("not a hostname")
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return fmt.Errorf("not a hostname")
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
				return fmt.Errorf("not a hostname (use the ASCII form of an internationalized name)")
			}
		}
	}
	return nil
}
