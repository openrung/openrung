package broker

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/openrung/openrung/brokerapi"
)

func TestAuthorizedRejectsInvalidTokens(t *testing.T) {
	withAuth := func(v string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/relays/register", nil)
		if v != "" {
			r.Header.Set("Authorization", v)
		}
		return r
	}

	// Empty configured token: open mode (gated at startup), authorize anything.
	if !authorized(withAuth(""), "") {
		t.Fatal("empty configured token should authorize any request")
	}
	// Correct bearer token authorizes.
	if !authorized(withAuth("Bearer s3cret"), "s3cret") {
		t.Fatal("correct bearer token should authorize")
	}
	// Everything else is rejected, including length-adjacent and case variants.
	for _, bad := range []string{"", "Bearer wrong", "s3cret", "Bearer s3cre", "Bearer s3crett", "bearer s3cret", "Bearer  s3cret"} {
		if authorized(withAuth(bad), "s3cret") {
			t.Errorf("authorized accepted invalid Authorization header %q", bad)
		}
	}
}

// TestServerRateLimitsRegister confirms the relay registration endpoint is
// behind the per-IP limiter (the pre-fix endpoint was unthrottled).
func TestServerRateLimitsRegister(t *testing.T) {
	const burst = 4
	server := NewServer(NewStore(), Config{SigningSeed: testSigningSeed(), RateLimits: RateLimits{RelayRegistration: RateLimit{PerSecond: 0.001, Burst: burst}}})
	status := 0
	for i := 0; i < burst+1; i++ {
		recorder := httptest.NewRecorder()
		server.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/api/v1/relays/register", nil))
		status = recorder.Code
		if i < burst && status == http.StatusTooManyRequests {
			t.Fatalf("request %d inside burst unexpectedly limited", i+1)
		}
	}
	if status != http.StatusTooManyRequests {
		t.Fatalf("expected 429 past the burst, got %d", status)
	}
}

// TestServerRefusesCrossSiteBrowserRequests pins that these endpoints refuse a
// browser acting for another website, and that refusals use nothing up, the
// address's rate limit included: the same request from an app or a relay is
// then accepted.
func TestServerRefusesCrossSiteBrowserRequests(t *testing.T) {
	sink := &memoryTelemetrySink{}
	budget := RateLimit{PerSecond: 0.001, Burst: 3} // the app's own requests below
	server := NewServer(NewStore(), Config{
		SigningSeed: testSigningSeed(), UserTokenKey: testUserTokenKey(), TelemetrySink: sink,
		RateLimits: RateLimits{Telemetry: budget, UserAuth: budget, RelayRegistration: budget},
	})
	post := func(path, body, header, value string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "text/plain")
		req.Header.Set(header, value)
		recorder := httptest.NewRecorder()
		server.ServeHTTP(recorder, req)
		return recorder
	}
	encode := func(v any) string {
		body, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}

	var issued brokerapi.UserChallenge
	if err := json.Unmarshal(post("/api/v1/users/challenge", "", "User-Agent", "app").Body.Bytes(), &issued); err != nil {
		t.Fatal(err)
	}
	signUp, err := brokerapi.SignUserAuth(newUserKey(t), issued.Challenge)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path, body string
		accepted   int
	}{
		{"/api/v1/telemetry/events", `{"events":[{"schema_version":1,"event_id":"event-1","event":"connection_attempted","occurred_at":"2026-06-20T12:00:00Z","client_id":"client-1","session_id":"session-1"}]}`, http.StatusAccepted},
		{"/api/v1/users/challenge", "", http.StatusCreated},
		{"/api/v1/users/auth", encode(signUp), http.StatusOK},
		{"/api/v1/relays/register", encode(signedIdentityRequest(t, identityStoreSeedA, nil, time.Now().UTC())), http.StatusCreated},
	} {
		for header, value := range map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://page.example"} {
			for range budget.Burst {
				if got := post(tc.path, tc.body, header, value); got.Code != http.StatusForbidden {
					t.Errorf("%s with %s: status %d, want 403", tc.path, header, got.Code)
				}
			}
		}
		if got := post(tc.path, tc.body, "User-Agent", "app"); got.Code != tc.accepted {
			t.Errorf("%s without a browser's headers: status %d, want %d: %s", tc.path, got.Code, tc.accepted, got.Body)
		}
	}
	if len(sink.records) != 1 {
		t.Errorf("%d telemetry records stored, want only the accepted one", len(sink.records))
	}
}
