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
	if err != nil || len(hubs) != 2 || hubs[0].host != "2001:db8::1" || hubs[1].token != "second==" {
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
	hubs, err := ParseHubRegistrations("hub.example:20000-20002=alpha,hub.example:20003-20005=beta," +
		"other.example:20000-20002=gamma,[2001:db8::1]:20005-20005=delta,192.0.2.1:20005-20005=epsilon")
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

		// An identityless tunnel remains reserved for its assigned hub.
		legacy := validRegisterRequest()
		tunnel(&legacy)
		legacy.PublicPort = 20001
		h := register(legacy, "alpha", http.StatusCreated)
		direct := signedIdentityRequest(t, identityStoreSeedA, func(r *relay.RegisterRequest) {
			r.PublicHost, r.PublicPort = legacy.PublicHost, legacy.PublicPort
			r.Transport = relay.TransportDirect
		}, now)
		register(direct, "volunteer", http.StatusForbidden)
		heartbeat(h, "alpha", http.StatusOK)
		register(legacy, "alpha", http.StatusCreated)

		// The range includes unused ports, both boundaries and adjacent hubs.
		direct = validRegisterRequest()
		direct.PublicHost = "hub.example"
		for _, port := range []int{20000, 20002, 20003, 20005} {
			direct.PublicPort = port
			register(direct, "volunteer", http.StatusForbidden)
		}
		for _, host := range []string{"HUB.EXAMPLE", "2001:db8:0::1", "2001:db8::1%eth0", "::ffff:192.0.2.1"} {
			direct.PublicHost = host
			register(direct, "volunteer", http.StatusForbidden)
		}
		direct.PublicHost = "hub.example"
		direct.NodeClass = relay.NodeClassFoundation
		register(direct, "foundation", http.StatusForbidden)

		// Enabling reservations leaves existing direct leases to expire.
		volunteer := signedIdentityRequest(t, identityStoreSeedA, func(r *relay.RegisterRequest) {
			r.PublicHost, r.PublicPort = "hub.example", 20004
		}, now)
		for _, tc := range []struct {
			req       relay.RegisterRequest
			token     string
			hubStatus int
		}{
			{volunteer, "volunteer", http.StatusNotFound},
			{direct, "foundation", http.StatusForbidden},
		} {
			prior, err := store.Register(tc.req, now.Add(-time.Second), 30*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			heartbeat(prior, tc.token, http.StatusNotFound)
			heartbeat(prior, "beta", tc.hubStatus)
			after, err := store.RelayByID(prior.ID, now)
			if err != nil || !after.ExpiresAt.Equal(prior.ExpiresAt) {
				t.Fatalf("reserved direct lease changed: expiry %v, want %v, err %v", after.ExpiresAt, prior.ExpiresAt, err)
			}
			legacy.PublicPort = tc.req.PublicPort
			register(legacy, "beta", http.StatusForbidden)
		}

		direct.PublicPort = 20006
		heartbeat(register(direct, "foundation", http.StatusCreated), "foundation", http.StatusOK)
		direct.NodeClass = relay.NodeClassVolunteer
		direct.PublicHost, direct.PublicPort = "direct.example", 20001
		heartbeat(register(direct, "volunteer", http.StatusCreated), "volunteer", http.StatusOK)
	})
}
