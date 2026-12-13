package broker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"openrung/internal/relay"
)

func TestHTTPGeoIPResolverParsesIpwhoisAndCaches(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.URL.Path != "/203.0.113.10" {
			t.Errorf("unexpected lookup path %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ip":"203.0.113.10","success":true,"country":"Japan","country_code":"JP","city":"Tokyo","latitude":35.6895,"longitude":139.6917,"connection":{"asn":64500,"org":"Example Customer","isp":"Example Hosting","domain":"hosting.example"}}`))
	}))
	defer server.Close()

	resolver := NewHTTPGeoIPResolver(server.URL)
	want := RelayGeo{
		GeoLocation: relay.GeoLocation{City: "Tokyo", Country: "Japan", CountryCode: "JP", Latitude: 35.6895, Longitude: 139.6917},
		Network:     "AS64500 Example Hosting",
	}
	for attempt := 0; attempt < 2; attempt++ {
		geo, err := resolver.Lookup(context.Background(), "203.0.113.10")
		if err != nil {
			t.Fatalf("lookup attempt %d: %v", attempt, err)
		}
		if geo != want {
			t.Fatalf("lookup attempt %d = %+v, want %+v", attempt, geo, want)
		}
	}
	if requests != 1 {
		t.Fatalf("expected second lookup to hit the cache, got %d requests", requests)
	}
}

func TestHTTPGeoIPResolverParsesIPAPIShape(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"success","country":"Germany","countryCode":"DE","city":"Berlin","lat":52.52,"lon":13.405,"isp":"Example Hosting","org":"Example Customer","as":"AS64500 Example Hosting GmbH"}`))
	}))
	defer server.Close()

	geo, err := NewHTTPGeoIPResolver(server.URL).Lookup(context.Background(), "198.51.100.7")
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}
	want := RelayGeo{
		GeoLocation: relay.GeoLocation{City: "Berlin", Country: "Germany", CountryCode: "DE", Latitude: 52.52, Longitude: 13.405},
		Network:     "AS64500 Example Hosting GmbH",
	}
	if geo != want {
		t.Fatalf("lookup = %+v, want %+v", geo, want)
	}
}

func TestHTTPGeoIPResolverCachesFailuresUntilTTL(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":false,"message":"reserved range"}`))
	}))
	defer server.Close()

	resolver := NewHTTPGeoIPResolver(server.URL)
	now := time.Date(2026, 7, 5, 12, 0, 0, 0, time.UTC)
	resolver.now = func() time.Time { return now }

	for attempt := 0; attempt < 2; attempt++ {
		if _, err := resolver.Lookup(context.Background(), "192.168.1.1"); err == nil {
			t.Fatalf("expected rejected lookup to fail on attempt %d", attempt)
		}
	}
	if requests != 1 {
		t.Fatalf("expected failure to be cached, got %d requests", requests)
	}

	now = now.Add(geoIPFailureCacheTTL + time.Second)
	if _, err := resolver.Lookup(context.Background(), "192.168.1.1"); err == nil {
		t.Fatal("expected retried lookup to fail")
	}
	if requests != 2 {
		t.Fatalf("expected failure cache to expire, got %d requests", requests)
	}
}

func TestHTTPGeoIPResolverRejectsEmptyLocation(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	defer server.Close()

	if _, err := NewHTTPGeoIPResolver(server.URL).Lookup(context.Background(), "203.0.113.10"); err == nil {
		t.Fatal("expected lookup without location fields to fail")
	}
}

func TestHTTPGeoIPResolverParsesIP2LocationShapeWithPlaceholderAndToken(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" || r.URL.Query().Get("ip") != "2001:db8::10" {
			t.Errorf("unexpected lookup URL %q", r.URL.String())
		}
		if got := r.Header.Get("Authorization"); got != "Bearer test-key" {
			t.Errorf("Authorization = %q, want the bearer token", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ip":"2001:db8::10","country_code":"US","country_name":"United States of America","region_name":"California","city_name":"Mountain View","latitude":37.38605,"longitude":-122.08385,"zip_code":"94043","time_zone":"-08:00","asn":"15169","as":"Google LLC","is_proxy":false}`))
	}))
	defer server.Close()

	resolver := NewHTTPGeoIPResolver(server.URL + "/?ip={ip}").WithToken(" test-key ")
	geo, err := resolver.Lookup(context.Background(), "2001:db8::10")
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}
	want := RelayGeo{
		GeoLocation: relay.GeoLocation{City: "Mountain View", Country: "United States of America", CountryCode: "US", Latitude: 37.38605, Longitude: -122.08385},
		Network:     "AS15169 Google LLC",
	}
	if geo != want {
		t.Fatalf("lookup = %+v, want %+v", geo, want)
	}
}

func TestHTTPGeoIPResolverSendsNoAuthorizationWithoutToken(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "" {
			t.Errorf("Authorization = %q, want none", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ip":"203.0.113.10","country_code":"JP","country_name":"Japan","city_name":"Tokyo","latitude":35.6895,"longitude":139.6917,"asn":"64500","as":"Example Hosting"}`))
	}))
	defer server.Close()

	geo, err := NewHTTPGeoIPResolver(server.URL+"/?ip={ip}").WithToken("").Lookup(context.Background(), "203.0.113.10")
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}
	if geo.City != "Tokyo" || geo.Network != "AS64500 Example Hosting" {
		t.Fatalf("lookup = %+v", geo)
	}
}

func TestDecodeGeoLocationDropsUnknownValuesAndToleratesOtherASNShapes(t *testing.T) {
	geo, err := decodeGeoLocation([]byte(`{"country_code":"DE","country_name":"Germany","city_name":"-","latitude":51.1657,"longitude":10.4515,"asn":"-","as":"-"}`))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	want := RelayGeo{GeoLocation: relay.GeoLocation{Country: "Germany", CountryCode: "DE", Latitude: 51.1657, Longitude: 10.4515}}
	if geo != want {
		t.Fatalf("decode = %+v, want %+v", geo, want)
	}

	for _, body := range []string{
		`{"city":"Tokyo","asn":{"asn":64500,"org":"Example"}}`,
		`{"city":"Tokyo","asn":"AS64500","org":"Example"}`,
	} {
		geo, err := decodeGeoLocation([]byte(body))
		if err != nil || geo.City != "Tokyo" {
			t.Fatalf("decode %s = %+v, %v", body, geo, err)
		}
	}
	geo, err = decodeGeoLocation([]byte(`{"city":"Tokyo","asn":64500,"as":"Example Hosting"}`))
	if err != nil || geo.Network != "AS64500 Example Hosting" {
		t.Fatalf("numeric asn: %+v, %v", geo, err)
	}
}
