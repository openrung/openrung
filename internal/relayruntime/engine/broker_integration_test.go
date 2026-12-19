// SPDX-License-Identifier: GPL-3.0-or-later

package engine

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/openrung/openrung/brokerapi"

	"openrung/internal/broker"
	"openrung/internal/relayruntime"
)

// The relay engine against the real broker server, both sides real: a user
// authenticates and asks for access, the broker issues a lease and answers
// only once the relay's next poll acknowledged it with its cursor; disabling
// the user then revokes the lease, which reaches the relay as a removal.
func TestLeaseSyncAgainstTheRealBroker(t *testing.T) {
	shortRotation(t, time.Hour)
	shortLeaseTiming(t)
	ts := httptest.NewServer(broker.NewServer(broker.NewStore(), broker.Config{
		SigningSeed:       bytes.Repeat([]byte{0x42}, 32),
		RegistrationToken: "reg-token",
		UserTokenKey:      bytes.Repeat([]byte{0x5a}, 32),
		APIToken:          "api-token",
	}))
	t.Cleanup(ts.Close)

	users := newRecordingUsers()
	eng := New(Config{
		BrokerURL:   ts.URL,
		Mode:        ModeDirect,
		Label:       "integration-relay",
		ListenPort:  freePort(t),
		Identity:    testIdentity,
		DisableXray: true,
		ConfigDir:   t.TempDir(),
	}, Events{})
	eng.cfg.HeartbeatInterval = 200 * time.Millisecond
	eng.newXrayUsers = func(Config, string) relayruntime.XrayUserManager { return users }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = eng.runDirectSession(ctx, &relayruntime.BrokerClient{BaseURL: ts.URL, Token: "reg-token"}, eng.cfg, "integration-relay", testIdentity, "198.51.100.41", directOnlyListenHost)
	}()
	t.Cleanup(func() { cancel(); <-done })
	eventually(t, 5*time.Second, "online", func() bool { return eng.Status().Phase == PhaseOnline })
	relayID := eng.Status().RelayID

	call := func(method, path, bearer string, body, out any) int {
		t.Helper()
		var payload []byte
		if body != nil {
			var err error
			if payload, err = json.Marshal(body); err != nil {
				t.Fatal(err)
			}
		}
		req, err := http.NewRequest(method, ts.URL+path, bytes.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if out != nil && resp.StatusCode < 300 {
			if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
				t.Fatalf("%s %s: %v", method, path, err)
			}
		}
		return resp.StatusCode
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	var challenge brokerapi.UserChallenge
	if code := call(http.MethodPost, "/api/v1/users/challenge", "", nil, &challenge); code != http.StatusCreated {
		t.Fatalf("challenge: %d", code)
	}
	authReq, err := brokerapi.SignUserAuth(key, challenge.Challenge)
	if err != nil {
		t.Fatal(err)
	}
	var auth brokerapi.UserAuthResponse
	if code := call(http.MethodPost, "/api/v1/users/auth", "", authReq, &auth); code != http.StatusOK {
		t.Fatalf("auth: %d", code)
	}

	var access brokerapi.AccessResponse
	if code := call(http.MethodPost, "/api/v1/access", auth.AccessToken, brokerapi.AccessRequest{}, &access); code != http.StatusOK {
		t.Fatalf("access: %d (the relay did not acknowledge the lease)", code)
	}
	if len(access.Relays) != 1 || access.Relays[0].ID != relayID {
		t.Fatalf("access relays = %+v, want the relay %s", access.Relays, relayID)
	}
	credential := access.Relays[0].ClientID
	if !users.has(credential) {
		t.Fatalf("the broker answered with credential %s, which the relay has not installed: %v", credential, users.acceptedIDs())
	}
	if emails := users.leaseEmails(); len(emails) != 1 || !strings.HasPrefix(emails[0], "lease-") {
		t.Fatalf("installed lease users = %v", emails)
	}

	if code := call(http.MethodPut, "/admin/api/users/"+auth.UserID+"/status", "api-token", map[string]string{"status": "disabled", "reason": "integration test"}, nil); code != http.StatusOK {
		t.Fatalf("disable: %d", code)
	}
	eventually(t, 3*time.Second, "the revoked lease removed from the relay", func() bool { return !users.has(credential) })
}
