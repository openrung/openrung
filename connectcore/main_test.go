// SPDX-License-Identifier: MPL-2.0

package connectcore

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
)

// TestMain keeps the suite off the network's real brokers. An engine connected
// with an empty broker URL uploads telemetry to the built-in endpoint, so a
// test that forgets to supply a loopback broker would send its fixtures there.
// The proxy below refuses every HTTPS request that leaves loopback, and the run
// fails naming the hosts that were asked for. Placeholder names under the
// reserved .example and .invalid domains are refused without failing the run.
func TestMain(m *testing.M) {
	os.Exit(runWithoutExternalHTTPS(m))
}

func runWithoutExternalHTTPS(m *testing.M) int {
	var mu sync.Mutex
	var hosts []string
	guard := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if !isPlaceholderHost(r.Host) && !slices.Contains(hosts, r.Host) {
			hosts = append(hosts, r.Host)
		}
		mu.Unlock()
		http.Error(w, "tests must not reach external hosts", http.StatusForbidden)
	}))
	defer guard.Close()

	if err := proxyHTTPSThrough(guard.URL); err != nil {
		fmt.Fprintln(os.Stderr, "connectcore tests:", err)
		return 1
	}

	code := m.Run()

	mu.Lock()
	defer mu.Unlock()
	if len(hosts) > 0 {
		fmt.Fprintf(os.Stderr, "connectcore tests: blocked HTTPS requests to external hosts %q; pass a loopback broker (newTelemetrySink) to Connect\n", hosts)
		return 1
	}
	return code
}

func isPlaceholderHost(hostport string) bool {
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		host = hostport
	}
	return strings.HasSuffix(host, ".example") || strings.HasSuffix(host, ".invalid")
}

// proxyHTTPSThrough makes proxyURL the HTTPS proxy of every transport that
// uses http.ProxyFromEnvironment, which reads the environment once per process
// and always bypasses loopback. The variables are put back afterwards so tests
// that inspect the environment see the caller's.
func proxyHTTPSThrough(proxyURL string) error {
	for name, value := range map[string]string{
		"HTTPS_PROXY": proxyURL, "https_proxy": proxyURL,
		"NO_PROXY": "", "no_proxy": "",
	} {
		if old, ok := os.LookupEnv(name); ok {
			defer os.Setenv(name, old)
		} else {
			defer os.Unsetenv(name)
		}
		if err := os.Setenv(name, value); err != nil {
			return err
		}
	}
	probe, err := http.NewRequest(http.MethodGet, "https://broker.example", nil)
	if err != nil {
		return err
	}
	got, err := http.ProxyFromEnvironment(probe)
	if err != nil {
		return err
	}
	if got == nil || got.String() != proxyURL {
		return fmt.Errorf("HTTPS proxy is %v, want the test guard %s", got, proxyURL)
	}
	return nil
}
