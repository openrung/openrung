// SPDX-License-Identifier: MPL-2.0

package punchcore

import (
	"errors"
	"net"
	"strings"
	"syscall"
	"testing"
)

func TestValidHubOrigin(t *testing.T) {
	for _, tc := range []struct{ host, endpoint string }{
		{"hub.example", ""},
		{"hub.example", "https://HUB.example:9444/"},
		{"8.8.8.8", "http://8.8.8.8"},
		{"2606:4700:4700::1111", "https://[2606:4700:4700::1111]:443"},
		{"64:ff9b::808:808", ""}, // NAT64 form of a public IPv4 address
	} {
		if !ValidHubOrigin(tc.endpoint, tc.host) {
			t.Errorf("rejected %q for %q", tc.endpoint, tc.host)
		}
	}
	for _, endpoint := range []string{
		"//hub.example", "file://hub.example", "https://elsewhere.example",
		"https://user@hub.example", "https://hub.example:0", "http://hub.example:65536",
		"https://hub.example:", "http://hub.example/api", "https://hub.example/%2f",
		"https://hub.example?", "https://hub.example#", "https://hub.example?foo=bar",
	} {
		if ValidHubOrigin(endpoint, "hub.example") {
			t.Errorf("accepted %q", endpoint)
		}
	}
	for _, host := range []string{
		"", "localhost", "hub.localhost", "hub.local", "metadata.google.internal", "127.1",
		"0.0.0.0", "127.0.0.1", "10.0.0.1", "100.64.0.1", "172.16.0.1", "192.168.1.1",
		"169.254.169.254", "224.0.0.1", "255.255.255.255", "::1", "fe80::1%lo", "fd00::1",
		"::ffff:127.0.0.1", "64:ff9b::a9fe:a9fe", "2002:7f00:1::",
	} {
		if ValidHubOrigin("", host) || ValidHubOrigin("https://"+net.JoinHostPort(host, "9444"), host) {
			t.Errorf("accepted %q", host)
		}
	}
}

func TestHubTransportChecksResolvedSocketBeforeConnect(t *testing.T) {
	stop := errors.New("socket protector stopped dial")
	transport := HubTransport(net.Dialer{Control: func(string, string, syscall.RawConn) error { return stop }})
	if transport.Proxy != nil {
		t.Fatal("hub transport inherited a proxy")
	}
	for _, address := range []string{"localhost:9444", "127.0.0.1:9444", "[::1]:9444"} {
		_, err := transport.DialContext(t.Context(), "tcp", address)
		if err == nil || !strings.Contains(err.Error(), "requires a public address") {
			t.Errorf("dial %s: %v", address, err)
		}
	}
	if _, err := transport.DialContext(t.Context(), "tcp", "8.8.8.8:9444"); !errors.Is(err, stop) {
		t.Fatalf("public dial did not retain socket protection: %v", err)
	}
}
