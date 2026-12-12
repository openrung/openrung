package main

import (
	"context"
	"crypto/ed25519"
	_ "embed"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"openrung/internal/broker"
	"openrung/internal/buildinfo"
	"openrung/internal/wssbridge"
)

//go:embed VERSION
var baseVersion string

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		// A failed -check-config has already printed its findings.
		if !errors.Is(err, errConfigInvalid) {
			slog.Error("broker stopped", "error", err)
		}
		os.Exit(1)
	}
}

// errConfigInvalid is what run returns when -check-config found a problem.
var errConfigInvalid = errors.New("configuration is invalid")

func run(args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("broker", flag.ExitOnError)
	flags.SetOutput(stderr)
	showVersion := flags.Bool("version", false, "print broker version and exit")
	printWSSTicketPublicKey := flags.Bool("print-wss-ticket-public-key", false, "print the active WSS ticket verification key and exit")
	checkConfig := flags.Bool("check-config", false, "validate the configuration as a start would, print each problem and exit; listens on nothing and opens no store")
	allowMissingSecrets := flags.Bool("allow-missing-secrets", false, "with -check-config: accept an environment without the required tokens, keys and database URLs, and validate what is set")
	var opts options
	flags.StringVar(&opts.addr, "addr", envDefault("OPENRUNG_ADDR", ":8080"), "HTTP listen address")
	flags.DurationVar(&opts.leaseTTL, "lease-ttl", 3*time.Minute, "relay lease TTL")
	flags.StringVar(&opts.telemetryFile, "telemetry-file", envDefault("OPENRUNG_TELEMETRY_FILE", "openrung-telemetry.jsonl"), "append-only client telemetry JSONL file (its directory must be writable)")
	flags.StringVar(&opts.telemetryStore, "telemetry-store", envDefault("OPENRUNG_TELEMETRY_STORE", "jsonl"), "telemetry storage backend: jsonl or postgres")
	flags.StringVar(&opts.telemetryDatabaseURL, "telemetry-database-url", envDefault("OPENRUNG_TELEMETRY_DATABASE_URL", os.Getenv("OPENRUNG_RELAY_DATABASE_URL")), "PostgreSQL database URL for telemetry (defaults to the relay database URL)")
	flags.DurationVar(&opts.statusInterval, "status-interval", time.Minute, "interval for broker network status logs; 0 disables")
	flags.StringVar(&opts.relayStore, "relay-store", envDefault("OPENRUNG_RELAY_STORE", "memory"), "relay state backend: memory or postgres")
	flags.StringVar(&opts.relayDatabaseURL, "relay-database-url", os.Getenv("OPENRUNG_RELAY_DATABASE_URL"), "PostgreSQL database URL for relay state")
	flags.StringVar(&opts.geoIPEndpoint, "geoip-endpoint", envDefault("OPENRUNG_GEOIP_ENDPOINT", broker.DefaultGeoIPEndpoint), "IP geolocation HTTP endpoint for relay city/country lookups (relay host is appended); 'off' disables")
	_ = flags.Parse(args)
	if *showVersion {
		fmt.Fprintln(stdout, versionInfo())
		return nil
	}
	if *allowMissingSecrets && !*checkConfig {
		return errors.New("-allow-missing-secrets is only valid with -check-config")
	}
	if *printWSSTicketPublicKey {
		wssTicketSeed, err := parseOptionalSeed("OPENRUNG_WSS_TICKET_SIGNING_SEED", os.Getenv("OPENRUNG_WSS_TICKET_SIGNING_SEED"), ed25519.SeedSize)
		if err != nil {
			return err
		}
		if len(wssTicketSeed) == 0 {
			return errors.New("OPENRUNG_WSS_TICKET_SIGNING_SEED is required")
		}
		publicKey := ed25519.NewKeyFromSeed(wssTicketSeed).Public().(ed25519.PublicKey)
		fmt.Fprintf(stdout, "%s=%s\n", wssbridge.TicketKeyID(publicKey), base64.StdEncoding.EncodeToString(publicKey))
		return nil
	}

	s, problems := loadSettings(opts)
	if *checkConfig {
		if *allowMissingSecrets {
			problems = withoutMissingSecrets(problems)
		}
		if len(problems) == 0 {
			fmt.Fprintln(stdout, "config ok")
			return nil
		}
		for _, p := range problems {
			fmt.Fprintln(stderr, p.err)
		}
		return errConfigInvalid
	}
	if len(problems) > 0 {
		errs := make([]error, len(problems))
		for i, p := range problems {
			errs[i] = p.err
		}
		return errors.Join(errs...)
	}
	return serve(s)
}

// options are the settings that have a command-line flag.
type options struct {
	addr                 string
	leaseTTL             time.Duration
	telemetryFile        string
	telemetryStore       string
	telemetryDatabaseURL string
	statusInterval       time.Duration
	relayStore           string
	relayDatabaseURL     string
	geoIPEndpoint        string
}

// settings is the broker's validated configuration: everything a start
// needs, read from the flags and the environment, with nothing opened yet.
type settings struct {
	options
	registrationToken     string
	foundationToken       string
	dashboardToken        string
	apiToken              string
	signingSeed           []byte
	wssTicketSeed         []byte
	userTokenKey          []byte
	accessTokenTTL        time.Duration
	enrollmentBurstLimit  int
	enrollmentDailyLimit  int
	accessLeaseTTL        time.Duration
	maxLeasesPerUser      int
	maxLeasesPerRelay     int
	sourceClassifier      *broker.SourceClassifierConfig
	relayUsagePageURL     string
	relayProbeEnabled     bool
	relayProbeTimeout     time.Duration
	relayProbeInterval    time.Duration
	maxNewRelayIDs        int
	rateLimits            broker.RateLimits
	relayListDefaultLimit int
	relayListMaxLimit     int
	wssTicketTTL          time.Duration
	wssTicketMaxStreams   int
}

// problem is one reason the broker would refuse to start.
type problem struct {
	err error
	// missingSecret marks a required token, key or database URL that is not
	// set at all, as opposed to a value that is set and invalid.
	missingSecret bool
}

func withoutMissingSecrets(problems []problem) []problem {
	var kept []problem
	for _, p := range problems {
		if !p.missingSecret {
			kept = append(kept, p)
		}
	}
	return kept
}

// loadSettings reads the configuration and runs every check that can stop a
// start, collecting all the problems instead of stopping at the first. It is
// the one path for a normal start and for -check-config, so it must stay free
// of side effects: no listener, no store, no network, no file.
func loadSettings(opts options) (settings, []problem) {
	s := settings{options: opts}
	var problems []problem
	invalid := func(err error) {
		if err != nil {
			problems = append(problems, problem{err: err})
		}
	}
	missing := func(err error) {
		problems = append(problems, problem{err: err, missingSecret: true})
	}
	named := func(name string, err error) error {
		if err == nil {
			return nil
		}
		return fmt.Errorf("%s: %w", name, err)
	}
	var err error

	s.wssTicketSeed, err = parseOptionalSeed("OPENRUNG_WSS_TICKET_SIGNING_SEED", os.Getenv("OPENRUNG_WSS_TICKET_SIGNING_SEED"), ed25519.SeedSize)
	invalid(err)
	// The user token key enables client enrollment/authentication; unset
	// leaves those routes unregistered.
	s.userTokenKey, err = parseOptionalSeed("OPENRUNG_USER_TOKEN_KEY", os.Getenv("OPENRUNG_USER_TOKEN_KEY"), 32)
	invalid(err)
	if s.accessTokenTTL, err = parseOptionalDuration("OPENRUNG_ACCESS_TOKEN_TTL"); err != nil {
		invalid(err)
	} else {
		invalid(named("OPENRUNG_ACCESS_TOKEN_TTL", broker.ValidateAccessTokenTTL(s.accessTokenTTL)))
	}
	s.enrollmentBurstLimit, err = parseOptionalInt("OPENRUNG_ENROLLMENT_BURST_LIMIT")
	invalid(err)
	s.enrollmentDailyLimit, err = parseOptionalInt("OPENRUNG_ENROLLMENT_DAILY_LIMIT")
	invalid(err)
	// Per-client relay credentials (access leases): lifetime and live caps.
	if s.accessLeaseTTL, err = parseOptionalDuration("OPENRUNG_ACCESS_LEASE_TTL"); err != nil {
		invalid(err)
	} else {
		invalid(named("OPENRUNG_ACCESS_LEASE_TTL", broker.ValidateAccessLeaseTTL(s.accessLeaseTTL)))
	}
	for _, leaseCap := range []struct {
		name   string
		target *int
	}{
		{"OPENRUNG_MAX_LEASES_PER_USER", &s.maxLeasesPerUser},
		{"OPENRUNG_MAX_LEASES_PER_RELAY", &s.maxLeasesPerRelay},
	} {
		if *leaseCap.target, err = parseOptionalInt(leaseCap.name); err != nil {
			invalid(err)
		} else {
			invalid(named(leaseCap.name, broker.ValidateLeaseCap(*leaseCap.target)))
		}
	}
	// Datacenter source classification of new user identities: off unless
	// the operator points it at the refreshed data files.
	s.sourceClassifier, err = sourceClassifierConfig()
	invalid(err)

	// Fail closed: with no registration token, anyone can register a relay and
	// poison the directory that clients route their VPN traffic through. Require
	// a token unless the operator explicitly opts into an open broker.
	s.registrationToken = os.Getenv("OPENRUNG_VOLUNTEER_TOKEN")
	if s.registrationToken == "" && !envTrue("OPENRUNG_ALLOW_ANONYMOUS_REGISTRATION") {
		missing(errors.New("OPENRUNG_VOLUNTEER_TOKEN is empty: refusing to start an open broker where anyone can register relays. Set OPENRUNG_VOLUNTEER_TOKEN, or set OPENRUNG_ALLOW_ANONYMOUS_REGISTRATION=true to run open intentionally"))
	}

	// The foundation token authorizes node_class=foundation registrations. It
	// must not equal the (shared, widely distributed) volunteer token, or every
	// volunteer-token holder could label a relay as foundation-operated and
	// clients would trust the signed lie.
	s.foundationToken = os.Getenv("OPENRUNG_FOUNDATION_TOKEN")
	if s.foundationToken != "" && s.foundationToken == s.registrationToken {
		invalid(errors.New("OPENRUNG_FOUNDATION_TOKEN must differ from OPENRUNG_VOLUNTEER_TOKEN: a shared value would let any holder of the volunteer token register a foundation relay"))
	}

	// The operational API token gates the machine-to-machine relay inventory
	// endpoint. Unset leaves that route unregistered; a value shared with any
	// other broker credential is refused outright (see validateAPIToken).
	s.dashboardToken = os.Getenv("OPENRUNG_DASHBOARD_TOKEN")
	s.apiToken = os.Getenv("OPENRUNG_API_TOKEN")

	s.relayUsagePageURL = strings.TrimSpace(os.Getenv("OPENRUNG_RELAY_USAGE_PAGE_URL"))
	invalid(named("OPENRUNG_RELAY_USAGE_PAGE_URL", broker.ValidateRelayUsagePageURL(s.relayUsagePageURL)))
	// Fail closed on the signing key too: a missing or malformed seed must
	// crash-loop (an ordinary, visible outage) rather than serve unsigned relay
	// lists, which healthz and old clients would never notice while every
	// verifying client silently lost discovery.
	signingKey := os.Getenv("OPENRUNG_RELAY_SIGNING_KEY")
	if s.signingSeed, err = broker.ParseSigningSeed(signingKey); err != nil {
		if signingKey == "" {
			missing(err)
		} else {
			invalid(err)
		}
	}
	// Checked after the seeds are parsed so a token that reuses signing key
	// material is caught with the same message as a reused bearer token.
	invalid(validateAPIToken(s.apiToken, []namedCredential{
		{name: "OPENRUNG_VOLUNTEER_TOKEN", value: s.registrationToken},
		{name: "OPENRUNG_FOUNDATION_TOKEN", value: s.foundationToken},
		{name: "OPENRUNG_DASHBOARD_TOKEN", value: s.dashboardToken},
		canonicalSeedCredential("OPENRUNG_RELAY_SIGNING_KEY", s.signingSeed),
		canonicalSeedCredential("OPENRUNG_WSS_TICKET_SIGNING_SEED", s.wssTicketSeed),
		canonicalSeedCredential("OPENRUNG_USER_TOKEN_KEY", s.userTokenKey),
	}))
	// Inbound reachability probe of direct relays' advertised endpoints: on
	// by default; empty durations apply broker.Config's built-in defaults.
	s.relayProbeTimeout, err = parseOptionalDuration("OPENRUNG_RELAY_PROBE_TIMEOUT")
	invalid(err)
	s.relayProbeInterval, err = parseOptionalDuration("OPENRUNG_RELAY_PROBE_INTERVAL")
	invalid(err)
	s.relayProbeEnabled, err = relayProbeEnabled(os.Getenv("OPENRUNG_RELAY_PROBE"), s.relayProbeTimeout, s.relayProbeInterval)
	invalid(err)

	if mode, err := relayStoreMode(opts.relayStore); err != nil {
		invalid(err)
	} else if mode == "postgres" && strings.TrimSpace(opts.relayDatabaseURL) == "" {
		missing(errors.New("OPENRUNG_RELAY_STORE=postgres requires OPENRUNG_RELAY_DATABASE_URL"))
	}
	if mode, err := telemetryStoreMode(opts.telemetryStore); err != nil {
		invalid(err)
	} else if mode == "postgres" && strings.TrimSpace(opts.telemetryDatabaseURL) == "" {
		missing(errMissingTelemetryDatabaseURL)
	}

	// Long-window cap on new relay identities per source IP; the empty default
	// applies broker.Config's built-in limit. Exempt the relay hub's addresses
	// so a wave of first-time tunnel volunteers is never throttled.
	s.maxNewRelayIDs, err = parseNewRelayIDCap(os.Getenv("OPENRUNG_MAX_NEW_RELAY_IDS_PER_IP_PER_DAY"))
	invalid(err)
	s.rateLimits, err = parseRateLimits()
	invalid(err)
	s.relayListDefaultLimit, s.relayListMaxLimit, err = parseRelayListLimits()
	invalid(err)
	s.wssTicketTTL, s.wssTicketMaxStreams, err = parseWSSTicketBounds()
	invalid(err)
	return s, problems
}

// serve starts the broker with validated settings and blocks until it stops.
func serve(s settings) error {
	slog.Info("relay list signing enabled", "key_id", broker.SigningKeyID(s.signingSeed))
	var sourceClassifier *broker.SourceClassifier
	if s.sourceClassifier != nil {
		var err error
		if sourceClassifier, err = broker.NewSourceClassifier(*s.sourceClassifier); err != nil {
			return err
		}
	} else if strings.TrimSpace(os.Getenv("OPENRUNG_ENROLLMENT_EXEMPT_CIDRS")) != "" {
		slog.Warn("OPENRUNG_ENROLLMENT_EXEMPT_CIDRS is set but datacenter source classification is disabled (OPENRUNG_SOURCE_ASN_DB unset)")
	}
	geoResolver := newGeoIPResolver(s.geoIPEndpoint)
	var relayProber broker.RelayProber
	if s.relayProbeEnabled {
		relayProber = broker.NewTCPRelayProber(s.relayProbeTimeout)
	}
	store, err := newRelayStore(s.relayStore, s.relayDatabaseURL)
	if err != nil {
		return err
	}
	defer store.Close()

	telemetrySink, err := newTelemetrySink(s.telemetryStore, s.telemetryFile, s.telemetryDatabaseURL)
	if err != nil {
		slog.Error("could not initialize telemetry storage", "error", err)
		return err
	}

	cfg := broker.Config{
		RegistrationToken: s.registrationToken,
		FoundationToken:   s.foundationToken,
		RelayLeaseTTL:     s.leaseTTL,
		TelemetrySink:     telemetrySink,
		DashboardToken:    s.dashboardToken,
		Version:           buildinfo.Version(baseVersion),
		Revision:          buildinfo.Revision(),
		APIToken:          s.apiToken,
		// The only proxies trusted for forwarded client IPs; empty trusts none (prod: loopback Caddy).
		TrustedProxyCIDRs:          splitAndTrim(os.Getenv("OPENRUNG_TRUSTED_PROXY_CIDRS")),
		MaxNewRelayIDsPerIPPerDay:  s.maxNewRelayIDs,
		RegistrationCapExemptCIDRs: splitAndTrim(os.Getenv("OPENRUNG_REGISTRATION_CAP_EXEMPT_CIDRS")),
		GeoIP:                      geoResolver,
		RelayProber:                relayProber,
		RelayProbeInterval:         s.relayProbeInterval,
		SigningSeed:                s.signingSeed,
		WSSTicketSigningSeed:       s.wssTicketSeed,
		WSSTicketTTL:               s.wssTicketTTL,
		WSSTicketMaxStreams:        s.wssTicketMaxStreams,
		RateLimits:                 s.rateLimits,
		RelayListDefaultLimit:      s.relayListDefaultLimit,
		RelayListMaxLimit:          s.relayListMaxLimit,
		UserTokenKey:               s.userTokenKey,
		AccessTokenTTL:             s.accessTokenTTL,
		EnrollmentBudget:           broker.EnrollmentBudget{BurstLimit: s.enrollmentBurstLimit, DailyLimit: s.enrollmentDailyLimit},
		AccessLeaseTTL:             s.accessLeaseTTL,
		MaxLeasesPerUser:           s.maxLeasesPerUser,
		MaxLeasesPerRelay:          s.maxLeasesPerRelay,
		SourceClassifier:           sourceClassifier,
		RelayUsagePageURL:          s.relayUsagePageURL,
	}
	if s.relayUsagePageURL != "" {
		slog.Info("relay usage page enabled", "url", s.relayUsagePageURL)
	}
	if len(s.userTokenKey) > 0 {
		slog.Info("client user authentication enabled")
	}
	// The Postgres store aggregates dashboard queries in SQL; the JSONL sink's
	// dashboard is aggregated in Go from its in-memory record set.
	if querier, ok := telemetrySink.(broker.TelemetryQuerier); ok {
		cfg.TelemetryQuerier = querier
	} else {
		cfg.TelemetryReader = telemetrySink
	}
	handler := broker.NewServer(store, cfg)
	maintenanceInterval := s.statusInterval
	if maintenanceInterval <= 0 {
		maintenanceInterval = time.Minute
	}
	go maintainBroker(store, telemetrySink, maintenanceInterval, s.statusInterval > 0)

	server := &http.Server{
		Addr:    s.addr,
		Handler: handler,
		// Bound every phase of a connection so slow-drip (slowloris-style)
		// clients cannot pin goroutines and file descriptors indefinitely. The
		// read window still fits a full 512 KiB telemetry upload on a very slow
		// link.
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       2 * time.Minute,
		WriteTimeout:      2 * time.Minute,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
	}
	shutdownContext, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()
	if sourceClassifier != nil {
		go sourceClassifier.Run(shutdownContext, 0)
	}
	if pruner, ok := telemetrySink.(broker.TelemetryPruner); ok {
		go pruneTelemetryLoop(shutdownContext, pruner, telemetryPruneInterval)
	}
	shutdownDone := make(chan struct{})
	go func() {
		<-shutdownContext.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := server.Shutdown(ctx); err != nil {
			slog.Error("could not gracefully stop broker", "error", err)
			_ = server.Close()
		}
		close(shutdownDone)
	}()

	slog.Info("starting broker", "version", buildinfo.Version(baseVersion), "revision", buildinfo.Revision(), "addr", s.addr, "lease_ttl", s.leaseTTL.String(), "telemetry_store", s.telemetryStore, "telemetry_file", s.telemetryFile, "relay_store", s.relayStore, "dashboard_enabled", s.dashboardToken != "", "operational_api_enabled", s.apiToken != "", "foundation_registration_enabled", s.foundationToken != "", "wss_ticket_issuance_enabled", len(s.wssTicketSeed) != 0, "status_interval", s.statusInterval.String(), "geoip_enabled", geoResolver != nil, "relay_probe_enabled", relayProber != nil, "source_classification_enabled", sourceClassifier != nil)
	err = server.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		<-shutdownDone
		err = nil
	}
	if closeErr := telemetrySink.Close(); closeErr != nil && err == nil {
		err = closeErr
	}
	return err
}

func versionInfo() string {
	return buildinfo.Info("broker", baseVersion)
}

// telemetryStorage is what both telemetry backends provide: the write path,
// the dashboard's read path, and a flush-on-shutdown Close.
type telemetryStorage interface {
	broker.TelemetrySink
	broker.TelemetryReader
	Close() error
}

var errMissingTelemetryDatabaseURL = errors.New("OPENRUNG_TELEMETRY_STORE=postgres requires OPENRUNG_TELEMETRY_DATABASE_URL (or OPENRUNG_RELAY_DATABASE_URL to share the relay database)")

func telemetryStoreMode(storeMode string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(storeMode)) {
	case "", "jsonl":
		return "jsonl", nil
	case "postgres":
		return "postgres", nil
	default:
		return "", errors.New("telemetry-store must be jsonl or postgres")
	}
}

func relayStoreMode(storeMode string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(storeMode)) {
	case "", "memory":
		return "memory", nil
	case "postgres":
		return "postgres", nil
	default:
		return "", errors.New("relay-store must be memory or postgres")
	}
}

func newTelemetrySink(storeMode, filePath, databaseURL string) (telemetryStorage, error) {
	mode, err := telemetryStoreMode(storeMode)
	if err != nil {
		return nil, err
	}
	if mode == "jsonl" {
		return broker.NewJSONLTelemetrySink(filePath)
	}
	if strings.TrimSpace(databaseURL) == "" {
		return nil, errMissingTelemetryDatabaseURL
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return broker.NewPostgresTelemetrySink(ctx, databaseURL)
}

func newRelayStore(storeMode, databaseURL string) (broker.RelayStore, error) {
	mode, err := relayStoreMode(storeMode)
	if err != nil {
		return nil, err
	}
	if mode == "memory" {
		return broker.NewStore(), nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return broker.NewPostgresStore(ctx, databaseURL)
}

// newGeoIPResolver returns nil (geo lookups disabled) for "off"-style values
// so operators can opt out without leaving the flag empty.
func newGeoIPResolver(endpoint string) broker.GeoIPResolver {
	switch strings.ToLower(strings.TrimSpace(endpoint)) {
	case "", "off", "disabled", "none":
		return nil
	default:
		return broker.NewHTTPGeoIPResolver(endpoint)
	}
}

// relayProbeEnabled reads OPENRUNG_RELAY_PROBE: false (probing disabled,
// every relay listed on its lease alone) for an "off"-style mode. Zero
// durations mean the built-in defaults; anything else malformed refuses to
// start rather than silently running without the check or with a nonsensical
// bound.
func relayProbeEnabled(mode string, timeout, interval time.Duration) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "off", "disabled", "none", "false", "0":
		return false, nil
	case "", "on", "enabled", "true", "1":
	default:
		return false, errors.New("OPENRUNG_RELAY_PROBE must be on or off")
	}
	if timeout < 0 {
		return false, errors.New("OPENRUNG_RELAY_PROBE_TIMEOUT must be a positive duration like 5s")
	}
	if interval < 0 {
		return false, errors.New("OPENRUNG_RELAY_PROBE_INTERVAL must be a positive duration like 5m")
	}
	return true, nil
}

// sourceClassifierConfig reads the datacenter source classifier's settings
// from OPENRUNG_SOURCE_ASN_DB and OPENRUNG_DATACENTER_ASN_LIST, or returns
// nil (classification disabled) when neither is set. Setting only one, a
// malformed exempt CIDR or max age refuses to start; data that cannot be
// loaded yet does not (enrollment answers 503 until it can).
func sourceClassifierConfig() (*broker.SourceClassifierConfig, error) {
	table := strings.TrimSpace(os.Getenv("OPENRUNG_SOURCE_ASN_DB"))
	list := strings.TrimSpace(os.Getenv("OPENRUNG_DATACENTER_ASN_LIST"))
	if table == "" && list == "" {
		return nil, nil
	}
	maxAge, err := parseOptionalDuration("OPENRUNG_SOURCE_ASN_MAX_AGE")
	if err != nil {
		return nil, err
	}
	cfg := broker.SourceClassifierConfig{
		ASNDBPath:             table,
		DatacenterASNListPath: list,
		ExemptCIDRs:           splitAndTrim(os.Getenv("OPENRUNG_ENROLLMENT_EXEMPT_CIDRS")),
		MaxAge:                maxAge,
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// parseRateLimits reads the OPENRUNG_RATE_LIMIT_* per-client budgets
// ("<per-second rate>:<burst>"); unset ones keep the broker's defaults.
func parseRateLimits() (broker.RateLimits, error) {
	var limits broker.RateLimits
	var problems []error
	for _, entry := range []struct {
		name   string
		target *broker.RateLimit
	}{
		{"OPENRUNG_RATE_LIMIT_RELAY_LIST", &limits.RelayList},
		{"OPENRUNG_RATE_LIMIT_WSS_TICKET", &limits.WSSTicket},
		{"OPENRUNG_RATE_LIMIT_TELEMETRY", &limits.Telemetry},
		{"OPENRUNG_RATE_LIMIT_USER_AUTH", &limits.UserAuth},
		{"OPENRUNG_RATE_LIMIT_ACCESS", &limits.Access},
		{"OPENRUNG_RATE_LIMIT_RELAY_REGISTRATION", &limits.RelayRegistration},
	} {
		limit, err := broker.ParseRateLimit(os.Getenv(entry.name))
		if err != nil {
			problems = append(problems, fmt.Errorf("%s: %w", entry.name, err))
			continue
		}
		*entry.target = limit
	}
	if len(problems) > 0 {
		return broker.RateLimits{}, errors.Join(problems...)
	}
	return limits, nil
}

// parseRelayListLimits reads the relay-list page sizes; zero keeps the
// broker's default for that bound.
func parseRelayListLimits() (defaultLimit, maxLimit int, err error) {
	if defaultLimit, err = parseOptionalInt("OPENRUNG_RELAY_LIST_DEFAULT_LIMIT"); err != nil {
		return 0, 0, err
	}
	if maxLimit, err = parseOptionalInt("OPENRUNG_RELAY_LIST_MAX_LIMIT"); err != nil {
		return 0, 0, err
	}
	if defaultLimit < 0 || maxLimit < 0 {
		return 0, 0, errors.New("OPENRUNG_RELAY_LIST_DEFAULT_LIMIT and OPENRUNG_RELAY_LIST_MAX_LIMIT must be positive")
	}
	if defaultLimit > 0 && maxLimit > 0 && defaultLimit > maxLimit {
		return 0, 0, errors.New("OPENRUNG_RELAY_LIST_DEFAULT_LIMIT must not exceed OPENRUNG_RELAY_LIST_MAX_LIMIT")
	}
	return defaultLimit, maxLimit, nil
}

// parseWSSTicketBounds reads the per-ticket lifetime and stream budget; zero
// keeps the broker's default. Out-of-range values fail startup here rather
// than in the ticket issuer.
func parseWSSTicketBounds() (time.Duration, int, error) {
	ttl, err := parseOptionalDuration("OPENRUNG_WSS_TICKET_TTL")
	if err != nil {
		return 0, 0, err
	}
	if ttl != 0 && (ttl < 2*time.Second || ttl > wssbridge.MaxTicketLifetime) {
		return 0, 0, fmt.Errorf("OPENRUNG_WSS_TICKET_TTL must be within [2s, %s]", wssbridge.MaxTicketLifetime)
	}
	streams, err := parseOptionalInt("OPENRUNG_WSS_TICKET_MAX_STREAMS")
	if err != nil {
		return 0, 0, err
	}
	if streams != 0 && (streams < 1 || streams > wssbridge.MaxTicketStreams) {
		return 0, 0, fmt.Errorf("OPENRUNG_WSS_TICKET_MAX_STREAMS must be within [1, %d]", wssbridge.MaxTicketStreams)
	}
	return ttl, streams, nil
}

// parseNewRelayIDCap maps OPENRUNG_MAX_NEW_RELAY_IDS_PER_IP_PER_DAY onto
// broker.Config's convention: empty keeps the built-in default, "off" (or any
// negative number) disables the cap, and a positive integer overrides it.
// Anything else refuses to start rather than silently running unguarded.
func parseNewRelayIDCap(value string) (int, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return 0, nil
	}
	if value == "off" {
		return -1, nil
	}
	parsed, err := strconv.Atoi(value)
	if err != nil || parsed == 0 {
		return 0, errors.New("OPENRUNG_MAX_NEW_RELAY_IDS_PER_IP_PER_DAY must be a non-zero integer or 'off'")
	}
	return parsed, nil
}

// namedCredential pairs a broker credential with the environment variable it
// came from, so validateAPIToken can name the collision it refuses instead of
// making the operator guess which value they reused.
type namedCredential struct {
	name  string
	value string
}

// canonicalSeedCredential compares the API token with the actual parsed seed,
// not its raw environment spelling. The base64 decoder ignores CR/LF and the
// optional WSS parser also trims surrounding whitespace, so comparing the raw
// strings would let two spellings of the same secret evade the collision guard.
func canonicalSeedCredential(name string, seed []byte) namedCredential {
	if len(seed) == 0 {
		return namedCredential{name: name}
	}
	return namedCredential{name: name, value: base64.StdEncoding.EncodeToString(seed)}
}

// validateAPIToken refuses an operational API token that duplicates another
// broker credential. Each collision would silently widen that credential's
// blast radius in a different direction: sharing a registration token would
// hand every relay operator the fleet inventory, sharing the dashboard token
// would put a browser-session secret into scripted machine-to-machine callers
// (and vice versa), and sharing either signing seed would leak private key
// material to whoever merely needed to read the inventory — the one that could
// forge a signed directory. Empty is not a collision: an unset token disables
// the endpoint, and an unset peer credential is simply not configured.
func validateAPIToken(apiToken string, others []namedCredential) error {
	if apiToken == "" {
		return nil
	}
	for _, other := range others {
		if other.value == "" {
			continue
		}
		if apiToken == other.value {
			return fmt.Errorf("OPENRUNG_API_TOKEN must differ from %s: a shared value would extend that credential's reach to every holder of the operational API token", other.name)
		}
	}
	return nil
}

func envDefault(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

// envTrue reports whether an env var is set to a truthy value.
func envTrue(key string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// splitAndTrim parses a comma-separated env value into a trimmed, non-empty slice.
func splitAndTrim(value string) []string {
	var out []string
	for _, part := range strings.Split(value, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// parseOptionalSeed decodes an optional standard-base64 secret of exactly
// size bytes; empty means unset.
func parseOptionalSeed(name, value string, size int) ([]byte, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, nil
	}
	seed, err := base64.StdEncoding.DecodeString(value)
	if err != nil {
		return nil, fmt.Errorf("%s must be standard base64", name)
	}
	if len(seed) != size {
		return nil, fmt.Errorf("%s must decode to %d bytes", name, size)
	}
	return append([]byte(nil), seed...), nil
}

// parseOptionalDuration reads an optional Go duration from the environment;
// empty means zero (the component's default).
func parseOptionalDuration(name string) (time.Duration, error) {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return 0, nil
	}
	parsed, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("%s must be a duration like 24h: %w", name, err)
	}
	return parsed, nil
}

// parseOptionalInt reads an optional integer from the environment; empty
// means zero (the component's default). Negative values are passed through,
// since some limits use them to mean "disabled".
func parseOptionalInt(name string) (int, error) {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return 0, nil
	}
	parsed, err := strconv.Atoi(value)
	if err != nil {
		return 0, fmt.Errorf("%s must be an integer", name)
	}
	return parsed, nil
}

// telemetryPruneInterval is how often telemetry retention runs. Everything it
// ages out is hour- or day-granular and a pass may scan whole tables, so it
// runs on its own slow loop rather than on the maintenance tick.
const telemetryPruneInterval = time.Hour

// pruneTelemetryLoop prunes once at startup and then every interval until ctx
// ends. Passes run one at a time, so a slow pass delays the next instead of
// overlapping it.
func pruneTelemetryLoop(ctx context.Context, pruner broker.TelemetryPruner, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	// Checked before every pass: with the context done and a tick pending the
	// select below may take either.
	for ctx.Err() == nil {
		pruneTelemetry(pruner, time.Now().UTC())
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
}

// pruneTelemetry runs one retention pass. Partial progress is logged even
// when a later step fails.
func pruneTelemetry(pruner broker.TelemetryPruner, now time.Time) {
	dropped, err := pruner.PruneTelemetry(now)
	for _, name := range dropped {
		slog.Info("telemetry partition dropped", "partition", name)
	}
	if err != nil {
		slog.Error("could not prune telemetry partitions", "error", err)
	}
}

func maintainBroker(store broker.RelayStore, telemetry broker.TelemetryReader, interval time.Duration, logStatus bool) {
	const activityWindow = 5 * time.Minute
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for now := range ticker.C {
		now = now.UTC()
		expired, err := store.Prune(now)
		if err != nil {
			slog.Error("could not prune broker state", "error", err)
			continue
		}
		for _, desc := range expired {
			slog.Info("relay expired", "relay_id", desc.ID, "last_heartbeat_at", desc.LastHeartbeatAt)
		}
		if !logStatus {
			continue
		}

		storeStats, err := store.Stats(now)
		if err != nil {
			slog.Error("could not read broker store stats", "error", err)
			continue
		}
		telemetryStats := broker.BuildOperationalTelemetryStats(
			telemetry.TelemetryRecords(now.Add(-activityWindow)),
			now,
			activityWindow,
		)
		slog.Info(
			"network status",
			"active_relays", storeStats.ActiveRelays,
			"advertised_session_capacity", storeStats.AdvertisedSessionCapacity,
			"clients_seen_5m", telemetryStats.ClientsSeen,
			"sessions_started_5m", telemetryStats.SessionsStarted,
			"connection_failures_5m", telemetryStats.Failures,
			"active_clients", telemetryStats.ActiveClients,
			"active_client_sessions", telemetryStats.ActiveSessions,
		)
	}
}
