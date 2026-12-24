package broker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/openrung/openrung/punchcore"

	"openrung/internal/relay"
)

func TestValidateRegisterRequest(t *testing.T) {
	req := validRegisterRequest()
	if err := validateRegisterRequest(req); err != nil {
		t.Fatalf("expected valid request: %v", err)
	}

	req.Protocol = "unknown"
	if err := validateRegisterRequest(req); err == nil {
		t.Fatal("expected protocol validation error")
	}
}

func TestHeartbeatRelayID(t *testing.T) {
	tests := []struct {
		name   string
		path   string
		wantID string
		wantOK bool
	}{
		{name: "canonical relay route", path: "/api/v1/relays/relay_abc/heartbeat", wantID: "relay_abc", wantOK: true},
		{name: "retired legacy prefix", path: "/api/v1/volunteers/relay_abc/heartbeat"},
		{name: "missing relay ID", path: "/api/v1/relays//heartbeat"},
		{name: "nested relay ID", path: "/api/v1/relays/group/relay_abc/heartbeat"},
		{name: "wrong suffix", path: "/api/v1/relays/relay_abc/pulse"},
		{name: "unrelated route", path: "/api/v1/telemetry/relay_abc/heartbeat"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			id, ok := heartbeatRelayID(test.path)
			if id != test.wantID || ok != test.wantOK {
				t.Fatalf("heartbeatRelayID(%q) = (%q, %v), want (%q, %v)", test.path, id, ok, test.wantID, test.wantOK)
			}
		})
	}
}

func TestCanonicalRelayRoutesRegisterAndHeartbeat(t *testing.T) {
	server := NewServer(NewStore(), Config{SigningSeed: testSigningSeed()})
	body, err := json.Marshal(validRegisterRequest())
	if err != nil {
		t.Fatalf("marshal register request: %v", err)
	}

	registerRecorder := httptest.NewRecorder()
	server.ServeHTTP(registerRecorder, httptest.NewRequest(http.MethodPost, "/api/v1/relays/register", bytes.NewReader(body)))
	if registerRecorder.Code != http.StatusCreated {
		t.Fatalf("register: expected 201, got %d: %s", registerRecorder.Code, registerRecorder.Body.String())
	}
	if got := registerRecorder.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("register Cache-Control = %q, want no-store", got)
	}

	var desc relay.Descriptor
	if err := json.Unmarshal(registerRecorder.Body.Bytes(), &desc); err != nil {
		t.Fatalf("decode descriptor: %v", err)
	}
	var registerFields map[string]any
	if err := json.Unmarshal(registerRecorder.Body.Bytes(), &registerFields); err != nil {
		t.Fatalf("decode registration fields: %v", err)
	}
	if _, ok := registerFields["lease_token"]; ok {
		t.Fatalf("legacy identityless registration unexpectedly returned lease_token: %s", registerRecorder.Body.String())
	}
	heartbeatRecorder := httptest.NewRecorder()
	heartbeatPath := "/api/v1/relays/" + desc.ID + "/heartbeat"
	server.ServeHTTP(heartbeatRecorder, httptest.NewRequest(http.MethodPost, heartbeatPath, nil))
	if heartbeatRecorder.Code != http.StatusOK {
		t.Fatalf("heartbeat: expected 200, got %d: %s", heartbeatRecorder.Code, heartbeatRecorder.Body.String())
	}
}

func TestStableRegistrationLeaseTokenRequiredAndNotListed(t *testing.T) {
	now := time.Now().UTC()
	server := NewServer(NewStore(), Config{SigningSeed: testSigningSeed(), RelayLeaseTTL: time.Minute})
	req := signedIdentityRequest(t, identityStoreSeedA, func(r *relay.RegisterRequest) {
		r.Transport = relay.TransportTunnel
	}, now)
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal register request: %v", err)
	}

	registerRecorder := httptest.NewRecorder()
	server.ServeHTTP(registerRecorder, httptest.NewRequest(http.MethodPost, "/api/v1/relays/register", bytes.NewReader(body)))
	if registerRecorder.Code != http.StatusCreated {
		t.Fatalf("register: expected 201, got %d: %s", registerRecorder.Code, registerRecorder.Body.String())
	}
	if got := registerRecorder.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("stable register Cache-Control = %q, want no-store", got)
	}
	var registration relay.RegisterResponse
	if err := json.Unmarshal(registerRecorder.Body.Bytes(), &registration); err != nil {
		t.Fatalf("decode registration: %v", err)
	}
	desc := registration.Descriptor
	if desc.LeaseToken == "" {
		t.Fatal("stable registration response omitted lease_token")
	}

	heartbeatPath := "/api/v1/relays/" + desc.ID + "/heartbeat"
	missingRecorder := httptest.NewRecorder()
	server.ServeHTTP(missingRecorder, httptest.NewRequest(http.MethodPost, heartbeatPath, nil))
	if missingRecorder.Code != http.StatusNotFound {
		t.Fatalf("missing-token heartbeat: expected 404, got %d: %s", missingRecorder.Code, missingRecorder.Body.String())
	}
	heartbeatBody, err := json.Marshal(relay.HeartbeatRequest{OK: true, LeaseToken: desc.LeaseToken})
	if err != nil {
		t.Fatalf("marshal heartbeat: %v", err)
	}
	validRecorder := httptest.NewRecorder()
	server.ServeHTTP(validRecorder, httptest.NewRequest(http.MethodPost, heartbeatPath, bytes.NewReader(heartbeatBody)))
	if validRecorder.Code != http.StatusOK {
		t.Fatalf("valid heartbeat: expected 200, got %d: %s", validRecorder.Code, validRecorder.Body.String())
	}

	listRecorder := httptest.NewRecorder()
	server.ServeHTTP(listRecorder, httptest.NewRequest(http.MethodGet, "/api/v1/relays", nil))
	if listRecorder.Code != http.StatusOK {
		t.Fatalf("list relays: expected 200, got %d: %s", listRecorder.Code, listRecorder.Body.String())
	}
	var listed struct {
		Relays []map[string]any `json:"relays"`
	}
	if err := json.Unmarshal(listRecorder.Body.Bytes(), &listed); err != nil {
		t.Fatalf("decode relay list: %v", err)
	}
	if len(listed.Relays) != 1 {
		t.Fatalf("listed relays = %d, want 1", len(listed.Relays))
	}
	if _, ok := listed.Relays[0]["lease_token"]; ok {
		t.Fatalf("public relay list leaked lease_token: %s", listRecorder.Body.String())
	}
}

func TestRelayVersionAPIMigration(t *testing.T) {
	server := NewServer(NewStore(), Config{SigningSeed: testSigningSeed()})
	requestBody, err := json.Marshal(validRegisterRequest())
	if err != nil {
		t.Fatalf("marshal canonical request: %v", err)
	}

	registerRecorder := httptest.NewRecorder()
	server.ServeHTTP(registerRecorder, httptest.NewRequest(http.MethodPost, "/api/v1/relays/register", bytes.NewReader(requestBody)))
	if registerRecorder.Code != http.StatusCreated {
		t.Fatalf("register canonical request: expected 201, got %d: %s", registerRecorder.Code, registerRecorder.Body.String())
	}
	var registered map[string]any
	if err := json.Unmarshal(registerRecorder.Body.Bytes(), &registered); err != nil {
		t.Fatalf("decode register response: %v", err)
	}
	assertRelayVersionFields(t, registered, "test")

	listRecorder := httptest.NewRecorder()
	server.ServeHTTP(listRecorder, httptest.NewRequest(http.MethodGet, "/api/v1/relays", nil))
	if listRecorder.Code != http.StatusOK {
		t.Fatalf("list relays: expected 200, got %d: %s", listRecorder.Code, listRecorder.Body.String())
	}
	var list struct {
		Relays []map[string]any `json:"relays"`
	}
	if err := json.Unmarshal(listRecorder.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode list response: %v", err)
	}
	if len(list.Relays) != 1 {
		t.Fatalf("listed relays = %d, want 1", len(list.Relays))
	}
	assertRelayVersionFields(t, list.Relays[0], "test")

	var legacyRequest map[string]any
	if err := json.Unmarshal(requestBody, &legacyRequest); err != nil {
		t.Fatalf("decode canonical request: %v", err)
	}
	delete(legacyRequest, "relay_version")
	legacyRequest["volunteer_version"] = "legacy-version"
	legacyBody, err := json.Marshal(legacyRequest)
	if err != nil {
		t.Fatalf("marshal legacy request: %v", err)
	}
	legacyRecorder := httptest.NewRecorder()
	NewServer(NewStore(), Config{SigningSeed: testSigningSeed()}).ServeHTTP(
		legacyRecorder,
		httptest.NewRequest(http.MethodPost, "/api/v1/relays/register", bytes.NewReader(legacyBody)),
	)
	if legacyRecorder.Code != http.StatusCreated {
		t.Fatalf("register legacy request: expected 201, got %d: %s", legacyRecorder.Code, legacyRecorder.Body.String())
	}
	var legacyRegistered map[string]any
	if err := json.Unmarshal(legacyRecorder.Body.Bytes(), &legacyRegistered); err != nil {
		t.Fatalf("decode legacy register response: %v", err)
	}
	assertRelayVersionFields(t, legacyRegistered, "legacy-version")
}

func assertRelayVersionFields(t *testing.T, fields map[string]any, want string) {
	t.Helper()
	if fields["relay_version"] != want {
		t.Fatalf("relay_version = %#v, want %q", fields["relay_version"], want)
	}
	if fields["volunteer_version"] != want {
		t.Fatalf("volunteer_version compatibility alias = %#v, want %q", fields["volunteer_version"], want)
	}
}

func TestRegisterRouteRejectsMalformedJSON(t *testing.T) {
	server := NewServer(NewStore(), Config{SigningSeed: testSigningSeed()})
	recorder := httptest.NewRecorder()
	server.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/api/v1/relays/register", strings.NewReader("{")))
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", recorder.Code, recorder.Body.String())
	}
}

func TestRetiredVolunteerWriteRoutesReturnNotFound(t *testing.T) {
	server := NewServer(NewStore(), Config{SigningSeed: testSigningSeed()})
	paths := []string{
		"/api/v1/volunteers/register",
		"/api/v1/volunteers/relay_abc/heartbeat",
	}
	for _, path := range paths {
		recorder := httptest.NewRecorder()
		server.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, path, nil))
		if recorder.Code != http.StatusNotFound {
			t.Errorf("POST %s: expected 404, got %d: %s", path, recorder.Code, recorder.Body.String())
		}
	}
}

func TestValidateExitModes(t *testing.T) {
	req := validRegisterRequest()
	req.ExitMode = relay.ExitModeDedicated
	if err := validateRegisterRequest(req); err != nil {
		t.Fatalf("expected dedicated exit mode to be schema-valid: %v", err)
	}
}

func TestValidateTransport(t *testing.T) {
	req := validRegisterRequest()

	req.Transport = relay.TransportTunnel
	if err := validateRegisterRequest(req); err != nil {
		t.Fatalf("expected tunnel transport to be valid: %v", err)
	}

	req.Transport = "" // empty is allowed and treated as direct downstream
	if err := validateRegisterRequest(req); err != nil {
		t.Fatalf("expected empty transport to be valid: %v", err)
	}

	req.Transport = "carrier-pigeon"
	if err := validateRegisterRequest(req); err == nil {
		t.Fatal("expected unknown transport to be rejected")
	}
}

func TestValidateExitHostRequiresTunnelTransport(t *testing.T) {
	req := validRegisterRequest()
	req.ExitHost = "198.51.100.7"
	if err := validateRegisterRequest(req); err == nil {
		t.Fatal("expected exit_host on direct transport to be rejected")
	}

	req.Transport = relay.TransportTunnel
	if err := validateRegisterRequest(req); err != nil {
		t.Fatalf("expected exit_host on tunnel transport to be valid: %v", err)
	}
}

func TestRegisterDefaultsTransportDirect(t *testing.T) {
	store := NewStore()
	desc, err := store.Register(validRegisterRequest(), time.Now().UTC(), time.Minute)
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	if desc.Transport != relay.TransportDirect {
		t.Fatalf("transport = %q, want %q", desc.Transport, relay.TransportDirect)
	}
}

func TestRegisterStoresAndReturnsLabel(t *testing.T) {
	for _, label := range []string{"happy-hippo", "自由中继-01"} {
		t.Run(label, func(t *testing.T) { testRegisterStoresAndReturnsLabel(t, label) })
	}
}

func testRegisterStoresAndReturnsLabel(t *testing.T, label string) {
	server := NewServer(NewStore(), Config{SigningSeed: testSigningSeed()})

	req := validRegisterRequest()
	req.Label = label
	body, _ := json.Marshal(req)
	recorder := httptest.NewRecorder()
	server.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/api/v1/relays/register", bytes.NewReader(body)))
	if recorder.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", recorder.Code, recorder.Body.String())
	}
	var desc relay.Descriptor
	if err := json.Unmarshal(recorder.Body.Bytes(), &desc); err != nil {
		t.Fatalf("decode descriptor: %v", err)
	}
	if desc.Label != label {
		t.Fatalf("expected label %s, got %q", label, desc.Label)
	}

	listRecorder := httptest.NewRecorder()
	server.ServeHTTP(listRecorder, httptest.NewRequest(http.MethodGet, "/api/v1/relays", nil))
	if !strings.Contains(listRecorder.Body.String(), `"label":"`+label+`"`) {
		t.Fatalf("expected label in list response: %s", listRecorder.Body.String())
	}
}

func TestRegisterRejectsUnsafeLabel(t *testing.T) {
	server := NewServer(NewStore(), Config{SigningSeed: testSigningSeed()})

	req := validRegisterRequest()
	req.Label = "<script>alert(1)</script>"
	body, _ := json.Marshal(req)
	recorder := httptest.NewRecorder()
	server.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/api/v1/relays/register", bytes.NewReader(body)))
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unsafe label, got %d: %s", recorder.Code, recorder.Body.String())
	}
}

func TestRegisterRejectsOversizedBody(t *testing.T) {
	server := NewServer(NewStore(), Config{SigningSeed: testSigningSeed()})

	oversized := []byte(`{"public_host":"` + strings.Repeat("a", maxRegisterBodyBytes) + `"}`)
	recorder := httptest.NewRecorder()
	server.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/api/v1/relays/register", bytes.NewReader(oversized)))
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for oversized register body, got %d: %s", recorder.Code, recorder.Body.String())
	}
}

func TestRegisterResolvesRelayLocation(t *testing.T) {
	resolver := &stubGeoResolver{geo: RelayGeo{GeoLocation: relay.GeoLocation{City: "Tokyo", Country: "Japan", CountryCode: "JP", Latitude: 35.6895, Longitude: 139.6917}, Network: "AS64500 Example Hosting"}}
	server := NewServer(NewStore(), Config{SigningSeed: testSigningSeed(), GeoIP: resolver})

	body, _ := json.Marshal(validRegisterRequest())
	recorder := httptest.NewRecorder()
	server.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/api/v1/relays/register", bytes.NewReader(body)))
	if recorder.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", recorder.Code, recorder.Body.String())
	}
	var desc relay.Descriptor
	if err := json.Unmarshal(recorder.Body.Bytes(), &desc); err != nil {
		t.Fatalf("decode descriptor: %v", err)
	}
	if desc.GeoLocation != resolver.geo.GeoLocation {
		t.Fatalf("expected register response to carry geo, got %+v", desc.GeoLocation)
	}

	listRecorder := httptest.NewRecorder()
	server.ServeHTTP(listRecorder, httptest.NewRequest(http.MethodGet, "/api/v1/relays", nil))
	listBody := listRecorder.Body.String()
	for _, want := range []string{`"city":"Tokyo"`, `"country":"Japan"`, `"country_code":"JP"`, `"latitude":35.6895`, `"longitude":139.6917`} {
		if !strings.Contains(listBody, want) {
			t.Fatalf("expected %s in list response: %s", want, listBody)
		}
	}
}

func TestRegisterGeolocatesTunnelRelayByExitHostWithoutExposingIt(t *testing.T) {
	resolver := &stubGeoResolver{geo: RelayGeo{GeoLocation: relay.GeoLocation{City: "Tehran", Country: "Iran", CountryCode: "IR"}, Network: "AS64500 Example Hosting"}}
	server := NewServer(NewStore(), Config{SigningSeed: testSigningSeed(), GeoIP: resolver})

	req := validRegisterRequest()
	req.PublicHost = "203.0.113.1" // relay hub
	req.Transport = relay.TransportTunnel
	req.ExitHost = "198.51.100.7" // relay's observed exit IP
	body, _ := json.Marshal(req)
	recorder := httptest.NewRecorder()
	server.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/api/v1/relays/register", bytes.NewReader(body)))
	if recorder.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", recorder.Code, recorder.Body.String())
	}
	if len(resolver.hosts) != 1 || resolver.hosts[0] != "198.51.100.7" {
		t.Fatalf("expected geo lookup against the exit host, got %v", resolver.hosts)
	}

	listRecorder := httptest.NewRecorder()
	server.ServeHTTP(listRecorder, httptest.NewRequest(http.MethodGet, "/api/v1/relays", nil))
	listBody := listRecorder.Body.String()
	if !strings.Contains(listBody, `"city":"Tehran"`) {
		t.Fatalf("expected exit-host geo in list response: %s", listBody)
	}
	// The relay's observed exit IP and its network must never leak through
	// the public API.
	for _, response := range []string{recorder.Body.String(), listBody} {
		if strings.Contains(response, "198.51.100.7") {
			t.Fatalf("exit host leaked into API response: %s", response)
		}
		if strings.Contains(response, "Example Hosting") {
			t.Fatalf("exit network leaked into API response: %s", response)
		}
	}
}

func TestHeartbeatBackfillsRelayLocation(t *testing.T) {
	resolver := &stubGeoResolver{err: errors.New("geoip endpoint down")}
	server := NewServer(NewStore(), Config{SigningSeed: testSigningSeed(), GeoIP: resolver})

	body, _ := json.Marshal(validRegisterRequest())
	recorder := httptest.NewRecorder()
	server.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/api/v1/relays/register", bytes.NewReader(body)))
	if recorder.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", recorder.Code, recorder.Body.String())
	}
	var desc relay.Descriptor
	if err := json.Unmarshal(recorder.Body.Bytes(), &desc); err != nil {
		t.Fatalf("decode descriptor: %v", err)
	}
	if desc.GeoLocation != (relay.GeoLocation{}) {
		t.Fatalf("expected failed lookup to leave geo empty, got %+v", desc.GeoLocation)
	}

	resolver.err = nil
	resolver.geo = RelayGeo{GeoLocation: relay.GeoLocation{City: "Osaka", Country: "Japan", CountryCode: "JP"}, Network: "AS64500 Example Hosting"}
	heartbeat := func() {
		t.Helper()
		heartbeatRecorder := httptest.NewRecorder()
		server.ServeHTTP(heartbeatRecorder, httptest.NewRequest(http.MethodPost, "/api/v1/relays/"+desc.ID+"/heartbeat", nil))
		if heartbeatRecorder.Code != http.StatusOK {
			t.Fatalf("expected 200 heartbeat, got %d: %s", heartbeatRecorder.Code, heartbeatRecorder.Body.String())
		}
	}
	heartbeat()

	listRecorder := httptest.NewRecorder()
	server.ServeHTTP(listRecorder, httptest.NewRequest(http.MethodGet, "/api/v1/relays", nil))
	if !strings.Contains(listRecorder.Body.String(), `"city":"Osaka"`) {
		t.Fatalf("expected heartbeat to backfill geo: %s", listRecorder.Body.String())
	}

	lookupsAfterBackfill := resolver.lookups
	heartbeat()
	if resolver.lookups != lookupsAfterBackfill {
		t.Fatalf("expected no further lookups once geo is stored, got %d after %d", resolver.lookups, lookupsAfterBackfill)
	}
}

func TestHeartbeatBackfillsRelayNetwork(t *testing.T) {
	// A descriptor located before the broker recorded networks has a location
	// and no network: the next heartbeat looks it up again.
	store := NewStore()
	resolver := &stubGeoResolver{geo: RelayGeo{GeoLocation: relay.GeoLocation{City: "Osaka", Country: "Japan", CountryCode: "JP"}}}
	server := NewServer(store, Config{SigningSeed: testSigningSeed(), GeoIP: resolver})

	body, _ := json.Marshal(validRegisterRequest())
	recorder := httptest.NewRecorder()
	server.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/api/v1/relays/register", bytes.NewReader(body)))
	if recorder.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", recorder.Code, recorder.Body.String())
	}
	var desc relay.Descriptor
	if err := json.Unmarshal(recorder.Body.Bytes(), &desc); err != nil {
		t.Fatalf("decode descriptor: %v", err)
	}
	stored := func() RelayGeo {
		t.Helper()
		listed, err := store.List(time.Now(), 10)
		if err != nil || len(listed) != 1 {
			t.Fatalf("list relays: %v (%d relays)", err, len(listed))
		}
		return relayGeoOf(listed[0])
	}
	if got := stored(); got != resolver.geo {
		t.Fatalf("stored geo = %+v, want %+v", got, resolver.geo)
	}

	resolver.geo.Network = "AS64500 Example Hosting"
	heartbeatRecorder := httptest.NewRecorder()
	server.ServeHTTP(heartbeatRecorder, httptest.NewRequest(http.MethodPost, "/api/v1/relays/"+desc.ID+"/heartbeat", nil))
	if heartbeatRecorder.Code != http.StatusOK {
		t.Fatalf("expected 200 heartbeat, got %d: %s", heartbeatRecorder.Code, heartbeatRecorder.Body.String())
	}
	if got := stored(); got != resolver.geo {
		t.Fatalf("stored geo after heartbeat = %+v, want %+v", got, resolver.geo)
	}
}

func TestHealthzReportsStoreFailure(t *testing.T) {
	server := NewServer(failingStore{Store: NewStore(), pingErr: errors.New("database down")}, Config{SigningSeed: testSigningSeed()})
	recorder := httptest.NewRecorder()
	server.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/healthz", nil))

	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d: %s", recorder.Code, recorder.Body.String())
	}
}

func TestListRelaysReportsStoreFailure(t *testing.T) {
	server := NewServer(failingStore{Store: NewStore(), listErr: errors.New("database down")}, Config{SigningSeed: testSigningSeed()})
	recorder := httptest.NewRecorder()
	server.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/relays?limit=5", nil))

	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d: %s", recorder.Code, recorder.Body.String())
	}
}

func TestListRelaysIsNeverCacheable(t *testing.T) {
	server := NewServer(NewStore(), Config{SigningSeed: testSigningSeed()})
	recorder := httptest.NewRecorder()
	server.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/relays", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", recorder.Code, recorder.Body.String())
	}
	// The signed success path adds no-transform so middleboxes on the cleartext
	// direct-IP path do not recompress the byte-exact signed body.
	if got := recorder.Header().Get("Cache-Control"); got != "no-store, no-transform" {
		t.Fatalf("expected no-store, no-transform cache control on relay list, got %q", got)
	}

	failingServer := NewServer(failingStore{Store: NewStore(), listErr: errors.New("database down")}, Config{SigningSeed: testSigningSeed()})
	failRecorder := httptest.NewRecorder()
	failingServer.ServeHTTP(failRecorder, httptest.NewRequest(http.MethodGet, "/api/v1/relays", nil))
	if got := failRecorder.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("expected no-store cache control on relay list error, got %q", got)
	}
}

func TestEmptyRelayListsEncodeAsJSONArray(t *testing.T) {
	server := NewServer(nilListStore{Store: NewStore()}, Config{SigningSeed: testSigningSeed()})
	recorder := httptest.NewRecorder()
	server.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/relays", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", recorder.Code, recorder.Body.String())
	}
	var body struct {
		Relays json.RawMessage `json:"relays"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if string(body.Relays) != "[]" {
		t.Fatalf("relays = %s, want []", body.Relays)
	}
}

func TestHeartbeatRouteRejectsMissingOrMalformedRelays(t *testing.T) {
	tests := []struct {
		name string
		path string
	}{
		{name: "missing relay", path: "/api/v1/relays/relay_missing/heartbeat"},
		{name: "malformed endpoint", path: "/api/v1/relays/relay_missing/pulse"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := NewServer(NewStore(), Config{SigningSeed: testSigningSeed()})
			recorder := httptest.NewRecorder()
			server.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, test.path, nil))
			if recorder.Code != http.StatusNotFound {
				t.Fatalf("expected 404, got %d: %s", recorder.Code, recorder.Body.String())
			}
		})
	}
}

// A rotating relay announces each credential on its heartbeat: the directory
// serves it from that heartbeat on, the response echoes what is now served,
// a heartbeat without one changes nothing, and an oversized value is refused
// like an oversized registration field.
func TestHeartbeatRotatesServedClientID(t *testing.T) {
	store := NewStore()
	now := time.Now().UTC()
	desc, err := store.Register(signedIdentityRequest(t, identityStoreSeedA, nil, now), now, time.Minute)
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	server := NewServer(store, Config{SigningSeed: testSigningSeed()})

	heartbeat := func(t *testing.T, body string) (int, relay.HeartbeatResponse, string) {
		t.Helper()
		recorder := httptest.NewRecorder()
		server.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/api/v1/relays/"+desc.ID+"/heartbeat", strings.NewReader(body)))
		var resp relay.HeartbeatResponse
		if recorder.Code == http.StatusOK {
			if err := json.Unmarshal(recorder.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode heartbeat response: %v", err)
			}
		}
		return recorder.Code, resp, recorder.Body.String()
	}
	servedClientID := func(t *testing.T) string {
		t.Helper()
		recorder := httptest.NewRecorder()
		server.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/relays", nil))
		if recorder.Code != http.StatusOK {
			t.Fatalf("list relays: %d: %s", recorder.Code, recorder.Body.String())
		}
		var out relay.ListResponse
		if err := json.Unmarshal(recorder.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode relay list: %v", err)
		}
		if len(out.Relays) != 1 {
			t.Fatalf("relay list has %d relays, want 1", len(out.Relays))
		}
		return out.Relays[0].ClientID
	}

	code, resp, body := heartbeat(t, `{"ok":true,"lease_token":"`+desc.LeaseToken+`"}`)
	if code != http.StatusOK {
		t.Fatalf("plain heartbeat: %d: %s", code, body)
	}
	if resp.ClientID != desc.ClientID {
		t.Fatalf("plain heartbeat echoed client_id %q, want the registered %q", resp.ClientID, desc.ClientID)
	}
	if got := servedClientID(t); got != desc.ClientID {
		t.Fatalf("directory serves %q before any rotation, want %q", got, desc.ClientID)
	}

	const rotated = "0f5c2f58-5d1e-4f1a-9a52-4e8a5d2b7c11"
	code, resp, body = heartbeat(t, `{"ok":true,"lease_token":"`+desc.LeaseToken+`","client_id":"`+rotated+`"}`)
	if code != http.StatusOK {
		t.Fatalf("rotating heartbeat: %d: %s", code, body)
	}
	if resp.ClientID != rotated {
		t.Fatalf("rotating heartbeat echoed %q, want %q", resp.ClientID, rotated)
	}
	if got := servedClientID(t); got != rotated {
		t.Fatalf("directory serves %q after rotation, want %q", got, rotated)
	}

	code, resp, body = heartbeat(t, `{"ok":true,"lease_token":"`+desc.LeaseToken+`"}`)
	if code != http.StatusOK || resp.ClientID != rotated {
		t.Fatalf("heartbeat without a credential: %d %q (%s), want 200 echoing %q", code, resp.ClientID, body, rotated)
	}
	if got := servedClientID(t); got != rotated {
		t.Fatalf("directory serves %q after an empty heartbeat, want %q kept", got, rotated)
	}

	// The JSON escapes below decode to a NUL and an ESC character, so the
	// handler (not the decoder) is what refuses them. Invalid UTF-8 cannot be
	// tested here: the decoder has already replaced it with U+FFFD.
	for name, bad := range map[string]string{
		"oversized":    strings.Repeat("a", maxRegisterFieldBytes+1),
		"NUL byte":     "0f5c2f58\\u0000dead",
		"control char": "0f5c2f58\\u001bdead",
	} {
		code, _, body = heartbeat(t, `{"ok":true,"lease_token":"`+desc.LeaseToken+`","client_id":"`+bad+`"}`)
		if code != http.StatusBadRequest {
			t.Fatalf("%s client_id: %d: %s, want 400", name, code, body)
		}
		if got := servedClientID(t); got != rotated {
			t.Fatalf("a refused heartbeat (%s) changed the served credential to %q", name, got)
		}
	}
}

// A legacy identityless relay renews without a lease token, which anyone
// authorized to heartbeat could send for its public ID: a credential on such
// a heartbeat is ignored and the response reports the unchanged one.
func TestHeartbeatCannotRotateLegacyRelayCredential(t *testing.T) {
	store := NewStore()
	desc, err := store.Register(validRegisterRequest(), time.Now().UTC(), time.Minute)
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	server := NewServer(store, Config{SigningSeed: testSigningSeed()})
	recorder := httptest.NewRecorder()
	server.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/api/v1/relays/"+desc.ID+"/heartbeat", strings.NewReader(`{"ok":true,"client_id":"0f5c2f58-5d1e-4f1a-9a52-4e8a5d2b7c11"}`)))
	if recorder.Code != http.StatusOK {
		t.Fatalf("legacy heartbeat: %d: %s", recorder.Code, recorder.Body.String())
	}
	var resp relay.HeartbeatResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.ClientID != desc.ClientID {
		t.Fatalf("response client_id = %q, want the unchanged %q", resp.ClientID, desc.ClientID)
	}
	listRecorder := httptest.NewRecorder()
	server.ServeHTTP(listRecorder, httptest.NewRequest(http.MethodGet, "/api/v1/relays", nil))
	var out relay.ListResponse
	if err := json.Unmarshal(listRecorder.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(out.Relays) != 1 || out.Relays[0].ClientID != desc.ClientID {
		t.Fatalf("directory serves %+v, want the registered credential", out.Relays)
	}
}

type stubGeoResolver struct {
	geo     RelayGeo
	err     error
	lookups int
	hosts   []string
}

func (s *stubGeoResolver) Lookup(_ context.Context, host string) (RelayGeo, error) {
	s.lookups++
	s.hosts = append(s.hosts, host)
	return s.geo, s.err
}

type failingStore struct {
	*Store
	pingErr error
	listErr error
}

type nilListStore struct {
	*Store
}

func (s nilListStore) List(time.Time, int) ([]relay.Descriptor, error) {
	return nil, nil
}

func (s nilListStore) ListRanked(time.Time, int) ([]relay.Descriptor, RankingInputs, error) {
	return nil, RankingInputs{}, nil
}

func (s failingStore) Ping(context.Context) error {
	return s.pingErr
}

func (s failingStore) List(now time.Time, limit int) ([]relay.Descriptor, error) {
	relays, _, err := s.ListRanked(now, limit)
	return relays, err
}

func (s failingStore) ListRanked(now time.Time, limit int) ([]relay.Descriptor, RankingInputs, error) {
	if s.listErr != nil {
		return nil, RankingInputs{}, s.listErr
	}
	return s.Store.ListRanked(now, limit)
}

func TestRegisterPunchOrigin(t *testing.T) {
	server := NewServer(NewStore(), Config{SigningSeed: testSigningSeed()})
	req := validRegisterRequest()
	req.Transport = relay.TransportTunnel
	req.PunchCapable = true
	for _, tc := range []struct {
		host, endpoint string
		want           int
	}{
		{"hub.example", "https://hub.example:9444", http.StatusCreated},
		{"hub.example", "", http.StatusCreated},
		{"hub.example", "https://other.example", http.StatusCreated},
		{"hub.example", "https://hub.example/other", http.StatusCreated},
		{"127.0.0.1", "http://127.0.0.1", http.StatusCreated},
		{"10.0.0.1", "", http.StatusCreated},
	} {
		req.PublicHost, req.PunchEndpoint = tc.host, tc.endpoint
		rec := postRegister(t, server, req, "")
		if rec.Code != tc.want {
			t.Errorf("host %q, endpoint %q: got %d, want %d", tc.host, tc.endpoint, rec.Code, tc.want)
		}
		// Invalid punch settings are dropped, not refused.
		valid := punchcore.ValidHubOrigin(tc.endpoint, tc.host)
		if desc := decodeDescriptor(t, rec); desc.PunchCapable != valid || (!valid && desc.PunchEndpoint != "") {
			t.Errorf("host %q, endpoint %q: punch %v %q", tc.host, tc.endpoint, desc.PunchCapable, desc.PunchEndpoint)
		}
	}
}
