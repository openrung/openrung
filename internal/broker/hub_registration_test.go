// SPDX-License-Identifier: GPL-3.0-or-later

package broker

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"openrung/internal/relay"
)

func TestParseHubRegistrations(t *testing.T) {
	if hubs, err := ParseHubRegistrations(""); err != nil || len(hubs) != 0 {
		t.Fatal("empty configuration should keep shared registration")
	}
	hubs, err := ParseHubRegistrations("[2001:db8::1]:1-1=first, [2001:db8::1]:2-65535=second==")
	if err != nil || len(hubs) != 2 || hubs[0].auth.host != "2001:db8::1" || hubs[1].token != "second==" {
		t.Fatal("expected adjacent IPv6 ranges with separate credentials")
	}
	for _, raw := range []string{
		" ", "secret", ":1-100=secret", "bad/host:1-100=secret", "hub:1-100=", "hub:1-100=bad secret",
		"hub:0-1=secret", "hub:1-65536=secret", "hub:5-2=secret", "hub:1-100=secret,",
		"hub:1-100=secret,other:1-100=secret", "hub:1-100=secret,HUB:100-200=other",
		"[2001:db8::1]:1-2=secret,[2001:db8:0::1]:2-3=other", "hub:1-2=reserved-secret",
	} {
		if _, err := ParseHubRegistrations(raw, "reserved-secret"); err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("expected a redacted error for %q", raw)
		}
	}
}

func TestHubEndpointScope(t *testing.T) {
	hubs, err := ParseHubRegistrations("hub.example:20000-20002=alpha,hub.example:20003-20005=beta,other.example:20000-20002=gamma")
	if err != nil {
		t.Fatal(err)
	}
	runIdentityStoreTest(t, func(t *testing.T, store RelayStore) {
		server := NewServer(store, Config{SigningSeed: testSigningSeed(), RelayLeaseTTL: time.Minute,
			HubRegistrations: hubs, RegistrationToken: "volunteer", FoundationToken: "foundation"})
		register := func(req relay.RegisterRequest, token string, want int) relay.Descriptor {
			t.Helper()
			rec := postRegister(t, server, req, token)
			if rec.Code != want {
				t.Fatalf("register %s:%d: got %d, want %d", req.PublicHost, req.PublicPort, rec.Code, want)
			}
			if want == http.StatusCreated {
				var resp relay.RegisterResponse
				if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
					t.Fatal(err)
				}
				return resp.Descriptor
			}
			return relay.Descriptor{}
		}
		heartbeat := func(desc relay.Descriptor, token string, want int) {
			t.Helper()
			req := httptest.NewRequest(http.MethodPost, "/api/v1/relays/"+desc.ID+"/heartbeat",
				strings.NewReader(`{"lease_token":"`+desc.LeaseToken+`"}`))
			req.Header.Set("Authorization", "Bearer "+token)
			rec := httptest.NewRecorder()
			server.ServeHTTP(rec, req)
			if rec.Code != want {
				t.Fatalf("heartbeat: got %d, want %d", rec.Code, want)
			}
		}

		// Check the assignment even for an endpoint with no current lease.
		tunnel := func(r *relay.RegisterRequest) {
			r.Transport, r.PublicHost, r.PublicPort = relay.TransportTunnel, "hub.example", 20000
		}
		now := time.Now().UTC()
		a := signedIdentityRequest(t, identityStoreSeedA, tunnel, now)
		b := signedIdentityRequest(t, identityStoreSeedB, tunnel, now)
		register(a, "gamma", http.StatusForbidden)
		register(a, "beta", http.StatusForbidden)
		old := register(a, "alpha", http.StatusCreated)
		register(b, "beta", http.StatusForbidden)
		heartbeat(old, "beta", http.StatusNotFound)
		heartbeat(old, "gamma", http.StatusNotFound)
		heartbeat(old, "volunteer", http.StatusNotFound)
		heartbeat(old, "alpha", http.StatusOK)
		next := register(b, "alpha", http.StatusCreated)
		heartbeat(old, "alpha", http.StatusNotFound)
		heartbeat(next, "alpha", http.StatusOK)

		// A hub may reuse a tunnel port, but cannot replace or renew a
		// direct relay even if its port falls inside the configured range.
		direct := validRegisterRequest()
		direct.PublicHost, direct.PublicPort = "hub.example", 20001
		d := register(direct, "volunteer", http.StatusCreated)
		a.PublicPort = direct.PublicPort
		register(a, "alpha", http.StatusForbidden)
		heartbeat(d, "alpha", http.StatusNotFound)
		heartbeat(d, "volunteer", http.StatusOK)
		direct.PublicPort = 20002
		direct.NodeClass = relay.NodeClassFoundation
		register(direct, "foundation", http.StatusCreated)
		a.PublicPort = direct.PublicPort
		register(a, "alpha", http.StatusForbidden)
	})
}
