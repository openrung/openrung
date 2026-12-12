package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"openrung/internal/broker"
)

func TestVersionInfo(t *testing.T) {
	// Injection and fallback resolution are internal/buildinfo's tests; this
	// guards the broker's wiring: its component name and embedded VERSION.
	want := "broker/" + strings.TrimSpace(baseVersion) + " revision="
	if got := versionInfo(); !strings.HasPrefix(got, want) {
		t.Fatalf("versionInfo() = %q, want prefix %q", got, want)
	}
}

// TestValidateAPIToken pins the startup credential-equality guard: the
// operational API token may not be any other broker credential, because each
// collision quietly hands operational-API holders a capability they were never
// meant to have (and, for the seeds, private signing key material).
func TestValidateAPIToken(t *testing.T) {
	const (
		apiToken     = "api-token"
		otherToken   = "other-token"
		signingSeed  = "QkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkI="
		ticketSeed   = "Q0NDQ0NDQ0NDQ0NDQ0NDQ0NDQ0NDQ0NDQ0NDQ0NDQ0M="
		unrelatedVar = "OPENRUNG_VOLUNTEER_TOKEN"
	)

	collisions := []struct {
		name  string
		peers []namedCredential
	}{
		{name: "volunteer token", peers: []namedCredential{{name: unrelatedVar, value: apiToken}}},
		{name: "foundation token", peers: []namedCredential{{name: "OPENRUNG_FOUNDATION_TOKEN", value: apiToken}}},
		{name: "dashboard token", peers: []namedCredential{{name: "OPENRUNG_DASHBOARD_TOKEN", value: apiToken}}},
		{name: "relay signing seed", peers: []namedCredential{{name: "OPENRUNG_RELAY_SIGNING_KEY", value: apiToken}}},
		{name: "wss ticket seed", peers: []namedCredential{{name: "OPENRUNG_WSS_TICKET_SIGNING_SEED", value: apiToken}}},
	}
	for _, test := range collisions {
		t.Run(test.name, func(t *testing.T) {
			err := validateAPIToken(apiToken, test.peers)
			if err == nil {
				t.Fatalf("accepted an API token equal to %s", test.peers[0].name)
			}
			// The operator must be told which value they reused.
			if !strings.Contains(err.Error(), test.peers[0].name) {
				t.Errorf("error %q does not name the colliding variable %s", err, test.peers[0].name)
			}
		})
	}

	distinct := []namedCredential{
		{name: unrelatedVar, value: otherToken},
		{name: "OPENRUNG_FOUNDATION_TOKEN", value: "foundation-token"},
		{name: "OPENRUNG_DASHBOARD_TOKEN", value: "dashboard-token"},
		{name: "OPENRUNG_RELAY_SIGNING_KEY", value: signingSeed},
		{name: "OPENRUNG_WSS_TICKET_SIGNING_SEED", value: ticketSeed},
	}
	if err := validateAPIToken(apiToken, distinct); err != nil {
		t.Fatalf("rejected a distinct API token: %v", err)
	}

	// An unset API token disables the endpoint, so it collides with nothing —
	// including the unset peers an open broker legitimately leaves empty.
	unset := []namedCredential{
		{name: unrelatedVar, value: ""},
		{name: "OPENRUNG_FOUNDATION_TOKEN", value: ""},
		{name: "OPENRUNG_DASHBOARD_TOKEN", value: ""},
	}
	if err := validateAPIToken("", unset); err != nil {
		t.Fatalf("rejected an unset API token: %v", err)
	}
	if err := validateAPIToken(apiToken, unset); err != nil {
		t.Fatalf("an unset peer credential must not count as a collision: %v", err)
	}
}

// The parsers accept harmless formatting variants around base64 seeds. The
// collision guard must compare the parsed material so those variants cannot
// hide that the API token discloses a signing seed.
func TestValidateAPITokenRejectsEquivalentSigningSeedEncodings(t *testing.T) {
	raw := []byte(strings.Repeat("s", 32))
	canonical := base64.StdEncoding.EncodeToString(raw)

	relaySeed, err := broker.ParseSigningSeed(canonical[:8] + "\n" + canonical[8:])
	if err != nil {
		t.Fatalf("parse relay seed with newline: %v", err)
	}
	wssSeed, err := parseOptionalSeed("OPENRUNG_WSS_TICKET_SIGNING_SEED", " \t"+canonical+"\r\n", ed25519.SeedSize)
	if err != nil {
		t.Fatalf("parse WSS seed with surrounding whitespace: %v", err)
	}

	for _, credential := range []namedCredential{
		canonicalSeedCredential("OPENRUNG_RELAY_SIGNING_KEY", relaySeed),
		canonicalSeedCredential("OPENRUNG_WSS_TICKET_SIGNING_SEED", wssSeed),
	} {
		t.Run(credential.name, func(t *testing.T) {
			if err := validateAPIToken(canonical, []namedCredential{credential}); err == nil {
				t.Fatalf("accepted an API token that reveals the parsed %s material", credential.name)
			}
		})
	}
}

func TestParseOptionalWSSTicketSeed(t *testing.T) {
	if seed, err := parseOptionalSeed("OPENRUNG_WSS_TICKET_SIGNING_SEED", "", ed25519.SeedSize); err != nil || seed != nil {
		t.Fatalf("empty seed = %x, %v", seed, err)
	}
	raw := []byte(strings.Repeat("t", 32))
	seed, err := parseOptionalSeed("OPENRUNG_WSS_TICKET_SIGNING_SEED", base64.StdEncoding.EncodeToString(raw), ed25519.SeedSize)
	if err != nil || string(seed) != string(raw) {
		t.Fatalf("parsed seed = %x, %v", seed, err)
	}
	for _, value := range []string{"not-base64", base64.StdEncoding.EncodeToString(raw[:31])} {
		if _, err := parseOptionalSeed("OPENRUNG_WSS_TICKET_SIGNING_SEED", value, ed25519.SeedSize); err == nil {
			t.Fatalf("accepted invalid seed %q", value)
		}
	}
}

func TestSourceClassifierConfigFromEnv(t *testing.T) {
	t.Setenv("OPENRUNG_SOURCE_ASN_DB", "")
	t.Setenv("OPENRUNG_DATACENTER_ASN_LIST", "")
	t.Setenv("OPENRUNG_ENROLLMENT_EXEMPT_CIDRS", "192.0.2.0/24")
	if c, err := sourceClassifierConfig(); err != nil || c != nil {
		t.Fatalf("unset: %v %v, want disabled", c, err)
	}
	t.Setenv("OPENRUNG_SOURCE_ASN_DB", "/nonexistent/ip2asn.tsv")
	if _, err := sourceClassifierConfig(); err == nil {
		t.Fatal("accepted a table without an ASN list")
	}
	// Both set: starts even though the data cannot be loaded yet.
	t.Setenv("OPENRUNG_DATACENTER_ASN_LIST", "/nonexistent/datacenter-asns.txt")
	if c, err := sourceClassifierConfig(); err != nil || c == nil {
		t.Fatalf("configured: %v %v", c, err)
	}
	t.Setenv("OPENRUNG_SOURCE_ASN_MAX_AGE", "weekly")
	if _, err := sourceClassifierConfig(); err == nil {
		t.Fatal("accepted a malformed max age")
	}
	t.Setenv("OPENRUNG_SOURCE_ASN_MAX_AGE", "")
	t.Setenv("OPENRUNG_ENROLLMENT_EXEMPT_CIDRS", "192.0.2.1")
	if _, err := sourceClassifierConfig(); err == nil {
		t.Fatal("accepted a malformed exempt CIDR")
	}
}

func TestParseRateLimits(t *testing.T) {
	t.Setenv("OPENRUNG_RATE_LIMIT_RELAY_LIST", "0.5:7")
	limits, err := parseRateLimits()
	if err != nil {
		t.Fatalf("parseRateLimits: %v", err)
	}
	if want := (broker.RateLimit{PerSecond: 0.5, Burst: 7}); limits.RelayList != want {
		t.Fatalf("relay list limit = %+v, want %+v", limits.RelayList, want)
	}
	if limits.Telemetry != (broker.RateLimit{}) {
		t.Fatalf("unset telemetry limit = %+v, want zero (default)", limits.Telemetry)
	}
	t.Setenv("OPENRUNG_RATE_LIMIT_ACCESS", "fast")
	if _, err := parseRateLimits(); err == nil || !strings.Contains(err.Error(), "OPENRUNG_RATE_LIMIT_ACCESS") {
		t.Fatalf("malformed limit error = %v, want it to name the variable", err)
	}
}

func TestParseRelayListLimits(t *testing.T) {
	for _, test := range []struct {
		defaultLimit, maxLimit string
		wantDefault, wantMax   int
		ok                     bool
	}{
		{ok: true},
		{defaultLimit: "3", maxLimit: "8", wantDefault: 3, wantMax: 8, ok: true},
		{defaultLimit: "8", maxLimit: "8", wantDefault: 8, wantMax: 8, ok: true},
		{defaultLimit: "9", maxLimit: "8"},
		{defaultLimit: "-1"},
		{maxLimit: "many"},
	} {
		t.Setenv("OPENRUNG_RELAY_LIST_DEFAULT_LIMIT", test.defaultLimit)
		t.Setenv("OPENRUNG_RELAY_LIST_MAX_LIMIT", test.maxLimit)
		gotDefault, gotMax, err := parseRelayListLimits()
		if (err == nil) != test.ok || gotDefault != test.wantDefault || gotMax != test.wantMax {
			t.Errorf("default=%q max=%q: got %d, %d, %v", test.defaultLimit, test.maxLimit, gotDefault, gotMax, err)
		}
	}
}

func TestParseWSSTicketBounds(t *testing.T) {
	for _, test := range []struct {
		ttl, streams string
		ok           bool
	}{
		{ok: true},
		{ttl: "90s", streams: "16", ok: true},
		{ttl: "1s"},
		{ttl: "24h"},
		{streams: "-1"},
		{streams: "1000000"},
	} {
		t.Setenv("OPENRUNG_WSS_TICKET_TTL", test.ttl)
		t.Setenv("OPENRUNG_WSS_TICKET_MAX_STREAMS", test.streams)
		if _, _, err := parseWSSTicketBounds(); (err == nil) != test.ok {
			t.Errorf("ttl=%q streams=%q: err = %v, want ok=%v", test.ttl, test.streams, err, test.ok)
		}
	}
}

// countingTelemetryPruner records each prune pass on a channel.
type countingTelemetryPruner struct{ passes chan time.Time }

func (p countingTelemetryPruner) PruneTelemetry(now time.Time) ([]string, error) {
	p.passes <- now
	return nil, nil
}

// TestPruneTelemetryLoop pins the loop's cadence: one pass at startup, one per
// interval after it, and none once the context ends.
func TestPruneTelemetryLoop(t *testing.T) {
	pruner := countingTelemetryPruner{passes: make(chan time.Time)}
	ctx, cancel := context.WithCancel(context.Background())
	exited := make(chan struct{})
	go func() {
		pruneTelemetryLoop(ctx, pruner, 10*time.Millisecond)
		close(exited)
	}()

	for pass := 1; pass <= 3; pass++ {
		select {
		case <-pruner.passes:
		case <-time.After(5 * time.Second):
			t.Fatalf("prune pass %d did not run", pass)
		}
	}
	cancel()
	select {
	case <-exited:
	case <-pruner.passes:
		// A pass already under way when the context ended; the loop must
		// still exit after it.
		select {
		case <-exited:
		case <-time.After(5 * time.Second):
			t.Fatal("prune loop kept running after its context ended")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("prune loop did not exit after its context ended")
	}
}

// brokerEnvKeys are the variables a -check-config test may set; each test
// starts with all of them empty so the developer's own environment cannot
// leak in.
var brokerEnvKeys = []string{
	"OPENRUNG_ADDR", "OPENRUNG_TELEMETRY_FILE", "OPENRUNG_TELEMETRY_STORE", "OPENRUNG_TELEMETRY_DATABASE_URL",
	"OPENRUNG_RELAY_STORE", "OPENRUNG_RELAY_DATABASE_URL", "OPENRUNG_GEOIP_ENDPOINT",
	"OPENRUNG_VOLUNTEER_TOKEN", "OPENRUNG_ALLOW_ANONYMOUS_REGISTRATION", "OPENRUNG_FOUNDATION_TOKEN",
	"OPENRUNG_DASHBOARD_TOKEN", "OPENRUNG_API_TOKEN", "OPENRUNG_RELAY_SIGNING_KEY",
	"OPENRUNG_WSS_TICKET_SIGNING_SEED", "OPENRUNG_WSS_TICKET_TTL", "OPENRUNG_WSS_TICKET_MAX_STREAMS",
	"OPENRUNG_USER_TOKEN_KEY", "OPENRUNG_ACCESS_TOKEN_TTL", "OPENRUNG_ENROLLMENT_BURST_LIMIT",
	"OPENRUNG_ENROLLMENT_DAILY_LIMIT", "OPENRUNG_ACCESS_LEASE_TTL", "OPENRUNG_MAX_LEASES_PER_USER",
	"OPENRUNG_MAX_LEASES_PER_RELAY", "OPENRUNG_SOURCE_ASN_DB", "OPENRUNG_DATACENTER_ASN_LIST",
	"OPENRUNG_SOURCE_ASN_MAX_AGE", "OPENRUNG_ENROLLMENT_EXEMPT_CIDRS", "OPENRUNG_RELAY_USAGE_PAGE_URL",
	"OPENRUNG_RELAY_PROBE", "OPENRUNG_RELAY_PROBE_TIMEOUT", "OPENRUNG_RELAY_PROBE_INTERVAL",
	"OPENRUNG_MAX_NEW_RELAY_IDS_PER_IP_PER_DAY", "OPENRUNG_RATE_LIMIT_RELAY_LIST", "OPENRUNG_RATE_LIMIT_WSS_TICKET",
	"OPENRUNG_RATE_LIMIT_TELEMETRY", "OPENRUNG_RATE_LIMIT_USER_AUTH", "OPENRUNG_RATE_LIMIT_ACCESS",
	"OPENRUNG_RATE_LIMIT_RELAY_REGISTRATION", "OPENRUNG_RELAY_LIST_DEFAULT_LIMIT", "OPENRUNG_RELAY_LIST_MAX_LIMIT",
	"OPENRUNG_TRUSTED_PROXY_CIDRS", "OPENRUNG_REGISTRATION_CAP_EXEMPT_CIDRS",
}

// checkConfig runs the broker with -check-config under env and returns its
// error and what it printed.
func checkConfig(t *testing.T, env map[string]string, extraArgs ...string) (err error, stdout, stderr string) {
	t.Helper()
	for _, key := range brokerEnvKeys {
		t.Setenv(key, "")
	}
	for key, value := range env {
		t.Setenv(key, value)
	}
	var out, errOut bytes.Buffer
	err = run(append([]string{"-check-config"}, extraArgs...), &out, &errOut)
	return err, out.String(), errOut.String()
}

// validBrokerEnv is a complete environment a broker starts with.
func validBrokerEnv() map[string]string {
	seed := func(fill string) string { return base64.StdEncoding.EncodeToString([]byte(strings.Repeat(fill, 32))) }
	return map[string]string{
		"OPENRUNG_VOLUNTEER_TOKEN":                  "volunteer-token",
		"OPENRUNG_FOUNDATION_TOKEN":                 "foundation-token",
		"OPENRUNG_DASHBOARD_TOKEN":                  "dashboard-token",
		"OPENRUNG_API_TOKEN":                        "api-token",
		"OPENRUNG_RELAY_SIGNING_KEY":                seed("a"),
		"OPENRUNG_WSS_TICKET_SIGNING_SEED":          seed("b"),
		"OPENRUNG_USER_TOKEN_KEY":                   seed("c"),
		"OPENRUNG_WSS_TICKET_TTL":                   "90s",
		"OPENRUNG_WSS_TICKET_MAX_STREAMS":           "16",
		"OPENRUNG_ACCESS_TOKEN_TTL":                 "12h",
		"OPENRUNG_ENROLLMENT_BURST_LIMIT":           "2",
		"OPENRUNG_ENROLLMENT_DAILY_LIMIT":           "5",
		"OPENRUNG_ACCESS_LEASE_TTL":                 "30m",
		"OPENRUNG_MAX_LEASES_PER_USER":              "4",
		"OPENRUNG_MAX_LEASES_PER_RELAY":             "500",
		"OPENRUNG_SOURCE_ASN_DB":                    "/nonexistent/ip2asn.tsv",
		"OPENRUNG_DATACENTER_ASN_LIST":              "/nonexistent/datacenter-asns.txt",
		"OPENRUNG_SOURCE_ASN_MAX_AGE":               "168h",
		"OPENRUNG_ENROLLMENT_EXEMPT_CIDRS":          "192.0.2.0/24, 2001:db8::/32",
		"OPENRUNG_RELAY_USAGE_PAGE_URL":             "https://usage.example.org",
		"OPENRUNG_RELAY_PROBE":                      "on",
		"OPENRUNG_RELAY_PROBE_TIMEOUT":              "5s",
		"OPENRUNG_RELAY_PROBE_INTERVAL":             "5m",
		"OPENRUNG_MAX_NEW_RELAY_IDS_PER_IP_PER_DAY": "off",
		"OPENRUNG_RATE_LIMIT_RELAY_LIST":            "0.5:7",
		"OPENRUNG_RATE_LIMIT_ACCESS":                "2:30",
		"OPENRUNG_RELAY_LIST_DEFAULT_LIMIT":         "8",
		"OPENRUNG_RELAY_LIST_MAX_LIMIT":             "8",
	}
}

func TestCheckConfigAcceptsValidEnvironment(t *testing.T) {
	err, stdout, stderr := checkConfig(t, validBrokerEnv())
	if err != nil || stdout != "config ok\n" || stderr != "" {
		t.Fatalf("valid environment: err=%v stdout=%q stderr=%q", err, stdout, stderr)
	}
}

// Every class of value that stops a start must fail the check with a line
// that names the variable.
func TestCheckConfigNamesInvalidValues(t *testing.T) {
	for _, test := range []struct{ key, value string }{
		// rate:burst budgets
		{"OPENRUNG_RATE_LIMIT_RELAY_LIST", "fast"},
		{"OPENRUNG_RATE_LIMIT_WSS_TICKET", "2"},
		{"OPENRUNG_RATE_LIMIT_TELEMETRY", "0:5"},
		{"OPENRUNG_RATE_LIMIT_USER_AUTH", "1:0"},
		{"OPENRUNG_RATE_LIMIT_ACCESS", "-1:5"},
		{"OPENRUNG_RATE_LIMIT_RELAY_REGISTRATION", "1:1.5"},
		// durations: malformed, then out of bounds
		{"OPENRUNG_ACCESS_TOKEN_TTL", "daily"},
		{"OPENRUNG_ACCESS_TOKEN_TTL", "30s"},
		{"OPENRUNG_ACCESS_TOKEN_TTL", "720h"},
		{"OPENRUNG_ACCESS_LEASE_TTL", "1"},
		{"OPENRUNG_ACCESS_LEASE_TTL", "10s"},
		{"OPENRUNG_ACCESS_LEASE_TTL", "48h"},
		{"OPENRUNG_WSS_TICKET_TTL", "1s"},
		{"OPENRUNG_WSS_TICKET_TTL", "24h"},
		{"OPENRUNG_SOURCE_ASN_MAX_AGE", "weekly"},
		{"OPENRUNG_SOURCE_ASN_MAX_AGE", "-1h"},
		{"OPENRUNG_RELAY_PROBE_TIMEOUT", "-5s"},
		{"OPENRUNG_RELAY_PROBE_INTERVAL", "soon"},
		// integers: malformed, then out of bounds
		{"OPENRUNG_MAX_LEASES_PER_USER", "many"},
		{"OPENRUNG_MAX_LEASES_PER_USER", "-1"},
		{"OPENRUNG_MAX_LEASES_PER_RELAY", "-3"},
		{"OPENRUNG_ENROLLMENT_BURST_LIMIT", "2.5"},
		{"OPENRUNG_ENROLLMENT_DAILY_LIMIT", "ten"},
		{"OPENRUNG_WSS_TICKET_MAX_STREAMS", "1000000"},
		{"OPENRUNG_MAX_NEW_RELAY_IDS_PER_IP_PER_DAY", "0"},
		{"OPENRUNG_RELAY_LIST_DEFAULT_LIMIT", "-1"},
		{"OPENRUNG_RELAY_LIST_MAX_LIMIT", "lots"},
		// prefix lists
		{"OPENRUNG_ENROLLMENT_EXEMPT_CIDRS", "192.0.2.0/24,192.0.2.1"},
		// modes, URLs and secrets that are set but malformed
		{"OPENRUNG_RELAY_PROBE", "maybe"},
		{"OPENRUNG_RELAY_USAGE_PAGE_URL", "http://usage.example.org"},
		{"OPENRUNG_RELAY_SIGNING_KEY", "not-base64"},
		{"OPENRUNG_WSS_TICKET_SIGNING_SEED", "c2hvcnQ="},
		{"OPENRUNG_USER_TOKEN_KEY", "c2hvcnQ="},
		{"OPENRUNG_API_TOKEN", "dashboard-token"},
		{"OPENRUNG_FOUNDATION_TOKEN", "volunteer-token"},
	} {
		t.Run(test.key+"="+test.value, func(t *testing.T) {
			env := validBrokerEnv()
			env[test.key] = test.value
			for _, args := range [][]string{nil, {"-allow-missing-secrets"}} {
				err, stdout, stderr := checkConfig(t, env, args...)
				if !errors.Is(err, errConfigInvalid) || stdout != "" {
					t.Fatalf("args %v: err=%v stdout=%q, want errConfigInvalid and no output", args, err, stdout)
				}
				if !strings.Contains(stderr, test.key) || strings.Count(stderr, "\n") != 1 {
					t.Fatalf("args %v: stderr = %q, want one line naming %s", args, stderr, test.key)
				}
			}
		})
	}
}

func TestCheckConfigRejectsDefaultPageSizeAboveMaximum(t *testing.T) {
	env := validBrokerEnv()
	env["OPENRUNG_RELAY_LIST_DEFAULT_LIMIT"] = "9"
	err, _, stderr := checkConfig(t, env)
	if !errors.Is(err, errConfigInvalid) || !strings.Contains(stderr, "OPENRUNG_RELAY_LIST_DEFAULT_LIMIT must not exceed OPENRUNG_RELAY_LIST_MAX_LIMIT") {
		t.Fatalf("err=%v stderr=%q", err, stderr)
	}
}

func TestCheckConfigReportsEveryProblem(t *testing.T) {
	env := validBrokerEnv()
	env["OPENRUNG_RATE_LIMIT_RELAY_LIST"] = "fast"
	env["OPENRUNG_RATE_LIMIT_ACCESS"] = "slow"
	env["OPENRUNG_ACCESS_LEASE_TTL"] = "48h"
	err, _, stderr := checkConfig(t, env)
	if !errors.Is(err, errConfigInvalid) || strings.Count(stderr, "\n") != 3 {
		t.Fatalf("err=%v stderr=%q, want three lines", err, stderr)
	}
	for _, key := range []string{"OPENRUNG_RATE_LIMIT_RELAY_LIST", "OPENRUNG_RATE_LIMIT_ACCESS", "OPENRUNG_ACCESS_LEASE_TTL"} {
		if !strings.Contains(stderr, key) {
			t.Errorf("stderr %q does not name %s", stderr, key)
		}
	}
}

// Required secrets that are absent fail a plain check and name the variable;
// -allow-missing-secrets accepts their absence and still validates the rest.
func TestCheckConfigMissingSecrets(t *testing.T) {
	limitsOnly := map[string]string{
		"OPENRUNG_RELAY_STORE":           "postgres",
		"OPENRUNG_TELEMETRY_STORE":       "postgres",
		"OPENRUNG_RATE_LIMIT_RELAY_LIST": "0.5:7",
		"OPENRUNG_ACCESS_LEASE_TTL":      "30m",
	}
	err, _, stderr := checkConfig(t, limitsOnly)
	if !errors.Is(err, errConfigInvalid) {
		t.Fatalf("missing secrets: err = %v", err)
	}
	for _, key := range []string{"OPENRUNG_VOLUNTEER_TOKEN", "OPENRUNG_RELAY_SIGNING_KEY", "OPENRUNG_RELAY_DATABASE_URL", "OPENRUNG_TELEMETRY_DATABASE_URL"} {
		if !strings.Contains(stderr, key) {
			t.Errorf("stderr %q does not name %s", stderr, key)
		}
	}
	if err, stdout, stderr := checkConfig(t, limitsOnly, "-allow-missing-secrets"); err != nil || stdout != "config ok\n" || stderr != "" {
		t.Fatalf("-allow-missing-secrets: err=%v stdout=%q stderr=%q", err, stdout, stderr)
	}
	limitsOnly["OPENRUNG_RELAY_STORE"] = "sqlite"
	if err, _, stderr := checkConfig(t, limitsOnly, "-allow-missing-secrets"); !errors.Is(err, errConfigInvalid) || !strings.Contains(stderr, "relay-store") {
		t.Fatalf("invalid store mode: err=%v stderr=%q", err, stderr)
	}
}

func TestAllowMissingSecretsNeedsCheckConfig(t *testing.T) {
	var out, errOut bytes.Buffer
	if err := run([]string{"-allow-missing-secrets"}, &out, &errOut); err == nil || errors.Is(err, errConfigInvalid) {
		t.Fatalf("err = %v, want a refusal to start", err)
	}
}

// The check must stay off the listen address, the stores and the files: the
// address is already taken (a start would fail on it), the database does not
// answer, and neither the telemetry file nor the source data exists before or
// after.
func TestCheckConfigOpensNothing(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	unanswered, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer unanswered.Close()
	accepted := make(chan struct{}, 1)
	go func() {
		if conn, err := unanswered.Accept(); err == nil {
			conn.Close()
			accepted <- struct{}{}
		}
	}()

	dir := t.TempDir()
	telemetryFile := filepath.Join(dir, "state", "telemetry.jsonl")
	env := validBrokerEnv()
	env["OPENRUNG_ADDR"] = listener.Addr().String()
	env["OPENRUNG_TELEMETRY_FILE"] = telemetryFile
	env["OPENRUNG_RELAY_STORE"] = "postgres"
	env["OPENRUNG_RELAY_DATABASE_URL"] = "postgres://broker@" + unanswered.Addr().String() + "/broker"
	env["OPENRUNG_GEOIP_ENDPOINT"] = "http://" + unanswered.Addr().String() + "/"
	env["OPENRUNG_SOURCE_ASN_DB"] = filepath.Join(dir, "ip2asn.tsv")
	env["OPENRUNG_DATACENTER_ASN_LIST"] = filepath.Join(dir, "datacenter-asns.txt")

	started := time.Now()
	if err, stdout, stderr := checkConfig(t, env); err != nil || stdout != "config ok\n" {
		t.Fatalf("err=%v stdout=%q stderr=%q", err, stdout, stderr)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Errorf("check took %s; it must not wait on anything", elapsed)
	}
	select {
	case <-accepted:
		t.Error("the check connected to the configured database or geolocation endpoint")
	case <-time.After(100 * time.Millisecond):
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("the check created %d entries under the state directory", len(entries))
	}
}
