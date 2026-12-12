package broker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"openrung/internal/relay"
)

// DefaultGeoIPEndpoint matches the provider the Android client and CLI already
// use for their own public-IP geo (see connectcore/clienttelemetry). The looked-up
// host is appended to the endpoint path, or replaces geoIPHostPlaceholder when
// the endpoint has one (for APIs that take the address as a query parameter,
// e.g. "https://api.ip2location.io/?ip={ip}").
const DefaultGeoIPEndpoint = "https://ipwho.is/"

const geoIPHostPlaceholder = "{ip}"

const (
	geoIPLookupTimeout    = 4 * time.Second
	geoIPSuccessCacheTTL  = 24 * time.Hour
	geoIPFailureCacheTTL  = 10 * time.Minute
	geoIPMaxCacheEntries  = 4096
	geoIPMaxResponseBytes = 64 << 10
)

// RelayGeo is what one lookup learns about a relay's exit address: its
// location, which clients see in the relay list, and the network that
// announces it, which only the admin dashboard shows.
type RelayGeo struct {
	relay.GeoLocation
	// Network is the announcing network as "AS<number> <name>"; either part
	// may be missing, and endpoints that report neither leave it empty.
	Network string
}

// relayGeoOf returns what a descriptor has resolved so far.
func relayGeoOf(desc relay.Descriptor) RelayGeo {
	return RelayGeo{GeoLocation: desc.GeoLocation, Network: desc.ExitNetwork}
}

// GeoIPResolver resolves the physical location and network of a relay's
// public endpoint. Lookups are best-effort: the broker registers and
// heartbeats relays normally when a lookup fails.
type GeoIPResolver interface {
	Lookup(ctx context.Context, host string) (RelayGeo, error)
}

// HTTPGeoIPResolver queries an ip-geolocation HTTP endpoint (ipwho.is by
// default; ip-api.com-style responses are understood too) and caches results
// per host so registrations and heartbeat backfills do not hammer the
// provider's rate limits.
type HTTPGeoIPResolver struct {
	endpoint string
	token    string
	client   *http.Client
	now      func() time.Time

	mu    sync.Mutex
	cache map[string]geoCacheEntry
}

type geoCacheEntry struct {
	geo       RelayGeo
	err       error
	expiresAt time.Time
}

func NewHTTPGeoIPResolver(endpoint string) *HTTPGeoIPResolver {
	endpoint = strings.TrimSpace(endpoint)
	if endpoint == "" {
		endpoint = DefaultGeoIPEndpoint
	}
	if !strings.Contains(endpoint, geoIPHostPlaceholder) && !strings.HasSuffix(endpoint, "/") {
		endpoint += "/"
	}
	return &HTTPGeoIPResolver{
		endpoint: endpoint,
		client:   &http.Client{Timeout: geoIPLookupTimeout},
		now:      time.Now,
		cache:    make(map[string]geoCacheEntry),
	}
}

// WithToken sends token as an "Authorization: Bearer" header on every lookup,
// for endpoints that take an API key that way (IP2Location.io). An
// empty token sends no header. The token never goes into the lookup URL, so it
// stays out of URL-bearing errors and logs.
func (r *HTTPGeoIPResolver) WithToken(token string) *HTTPGeoIPResolver {
	r.token = strings.TrimSpace(token)
	return r
}

func (r *HTTPGeoIPResolver) lookupURL(host string) string {
	if strings.Contains(r.endpoint, geoIPHostPlaceholder) {
		return strings.ReplaceAll(r.endpoint, geoIPHostPlaceholder, url.QueryEscape(host))
	}
	return r.endpoint + url.PathEscape(host)
}

func (r *HTTPGeoIPResolver) Lookup(ctx context.Context, host string) (RelayGeo, error) {
	host = strings.TrimSpace(host)
	if host == "" {
		return RelayGeo{}, errors.New("geoip lookup requires a host")
	}

	if entry, ok := r.cached(host); ok {
		return entry.geo, entry.err
	}

	geo, err := r.fetch(ctx, host)
	// Context cancellations describe the caller, not the host; retrying later
	// may well succeed, so don't poison the cache with them.
	if err == nil || !errors.Is(err, context.Canceled) {
		r.store(host, geo, err)
	}
	return geo, err
}

func (r *HTTPGeoIPResolver) cached(host string) (geoCacheEntry, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.cache[host]
	if !ok || r.now().After(entry.expiresAt) {
		return geoCacheEntry{}, false
	}
	return entry, true
}

func (r *HTTPGeoIPResolver) store(host string, geo RelayGeo, err error) {
	ttl := geoIPSuccessCacheTTL
	if err != nil {
		ttl = geoIPFailureCacheTTL
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	if len(r.cache) >= geoIPMaxCacheEntries {
		for key, entry := range r.cache {
			if now.After(entry.expiresAt) {
				delete(r.cache, key)
			}
		}
		if len(r.cache) >= geoIPMaxCacheEntries {
			r.cache = make(map[string]geoCacheEntry)
		}
	}
	r.cache[host] = geoCacheEntry{geo: geo, err: err, expiresAt: now.Add(ttl)}
}

func (r *HTTPGeoIPResolver) fetch(ctx context.Context, host string) (RelayGeo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.lookupURL(host), nil)
	if err != nil {
		return RelayGeo{}, err
	}
	req.Header.Set("Accept", "application/json")
	if r.token != "" {
		req.Header.Set("Authorization", "Bearer "+r.token)
	}

	resp, err := r.client.Do(req)
	if err != nil {
		return RelayGeo{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return RelayGeo{}, fmt.Errorf("geoip endpoint returned status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, geoIPMaxResponseBytes))
	if err != nil {
		return RelayGeo{}, err
	}
	return decodeGeoLocation(body)
}

// geoIPLookupResponse covers the ipwho.is ("success"/"country_code"/
// "latitude"/"connection"), ip-api.com ("status"/"countryCode"/"lat"/"as") and
// IP2Location.io ("city_name"/"country_name"/"asn"/"as") response shapes.
type geoIPLookupResponse struct {
	Success          *bool   `json:"success"`
	Status           string  `json:"status"`
	Message          string  `json:"message"`
	City             string  `json:"city"`
	CityName         string  `json:"city_name"`
	Country          string  `json:"country"`
	CountryName      string  `json:"country_name"`
	CountryCode      string  `json:"country_code"`
	CountryCodeCamel string  `json:"countryCode"`
	Latitude         float64 `json:"latitude"`
	Longitude        float64 `json:"longitude"`
	Lat              float64 `json:"lat"`
	Lon              float64 `json:"lon"`
	AS               string  `json:"as"`
	// ASN is IP2Location.io's AS number, a string such as "15169". Other
	// endpoints use the same key for an object or a number, so it is decoded
	// leniently (see asNumber).
	ASN        json.RawMessage `json:"asn"`
	ISP        string          `json:"isp"`
	Org        string          `json:"org"`
	Connection struct {
		ASN int64  `json:"asn"`
		ISP string `json:"isp"`
		Org string `json:"org"`
	} `json:"connection"`
}

// network names the announcing network as "AS<number> <name>". ip-api.com
// reports that string whole; ipwho.is and IP2Location.io report its parts.
func (p geoIPLookupResponse) network() string {
	if as := knownValue(p.AS); as != "" {
		if number := p.asNumber(); number != "" && !strings.HasPrefix(as, "AS") {
			return "AS" + number + " " + as
		}
		return as
	}
	name := strings.TrimSpace(firstNonEmpty(p.Connection.ISP, p.Connection.Org, p.ISP, p.Org))
	if p.Connection.ASN > 0 {
		return strings.TrimSpace(fmt.Sprintf("AS%d %s", p.Connection.ASN, name))
	}
	return name
}

// asNumber returns the top-level "asn" when it is a plain AS number, written
// as a string or a JSON number, and "" otherwise.
func (p geoIPLookupResponse) asNumber() string {
	raw := strings.Trim(strings.TrimSpace(string(p.ASN)), `"`)
	if raw == "" || strings.Trim(raw, "0123456789") != "" {
		return ""
	}
	return raw
}

// knownValue trims s and drops the "-" that IP2Location.io returns for fields
// it has no value for.
func knownValue(s string) string {
	s = strings.TrimSpace(s)
	if s == "-" {
		return ""
	}
	return s
}

func decodeGeoLocation(body []byte) (RelayGeo, error) {
	var parsed geoIPLookupResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return RelayGeo{}, fmt.Errorf("decode geoip response: %w", err)
	}
	failed := (parsed.Success != nil && !*parsed.Success) ||
		(parsed.Status != "" && parsed.Status != "success")
	if failed {
		message := strings.TrimSpace(parsed.Message)
		if message == "" {
			message = "lookup failed"
		}
		return RelayGeo{}, fmt.Errorf("geoip endpoint rejected lookup: %s", message)
	}

	geo := RelayGeo{
		GeoLocation: relay.GeoLocation{
			City:        knownValue(firstNonEmpty(parsed.City, parsed.CityName)),
			Country:     knownValue(firstNonEmpty(parsed.Country, parsed.CountryName)),
			CountryCode: knownValue(firstNonEmpty(parsed.CountryCode, parsed.CountryCodeCamel)),
			Latitude:    parsed.Latitude,
			Longitude:   parsed.Longitude,
		},
		Network: parsed.network(),
	}
	if geo.Latitude == 0 && geo.Longitude == 0 {
		geo.Latitude, geo.Longitude = parsed.Lat, parsed.Lon
	}
	if geo == (RelayGeo{}) {
		return RelayGeo{}, errors.New("geoip endpoint returned no location fields")
	}
	return geo, nil
}
