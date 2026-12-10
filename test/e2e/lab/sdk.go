// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package lab

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// SDKService is the service name of the SDK's headless host.
const SDKService = "sdkclient"

// SDK modes, as sdkclient's -mode flag takes them.
const (
	SDKAuto   = "auto"
	SDKAlways = "always"
	SDKOff    = "off"
)

// SDK is a running headless SDK host (sdkclient): an application that embeds
// the SDK, reduced to the SDK itself. It owns a loopback proxy in the user's
// node. A request made through that proxy is a request the application makes
// to one of its backends.
type SDK struct {
	Name string
	Node string
	// HTTPProxy and SOCKSProxy are the proxy as URLs with this run's
	// credentials: the same port, spoken to as an HTTP proxy (CONNECT) or as
	// SOCKS5 with names resolved by the proxy.
	HTTPProxy  string
	SOCKSProxy string
	logStart   int64
	// socksOnly sends https URLs through the SOCKS5 side too.
	socksOnly bool
}

// SDKRun is one start of the application that embeds the SDK.
type SDKRun struct {
	Mode  string
	Hosts []string
	// Restart starts the application again on the state its last run left.
	// Otherwise it starts as a fresh installation.
	Restart bool
	// NoTelemetry is the application turning the SDK's telemetry off.
	NoTelemetry bool
}

// StartSDK runs sdkclient as a fresh installation in the user's node against
// the lab broker, with the given mode and declared hosts, and waits until it
// has printed its proxy. It trusts the lab CA, so the engine's HTTPS checks
// through a relay reach the internet stand-in.
func StartSDK(mode string, hosts ...string) (*SDK, error) {
	return StartSDKRun(SDKRun{Mode: mode, Hosts: hosts})
}

// StartSDKRun is StartSDK with every choice an application has.
func StartSDKRun(run SDKRun) (*SDK, error) {
	if !run.Restart {
		if err := os.RemoveAll(StateDir(SDKService)); err != nil {
			return nil, err
		}
	}
	sdk := &SDK{Name: SDKService, Node: "user", logStart: LogSize(SDKService)}
	argv := []string{"sdkclient", "-mode", run.Mode, "-hosts", strings.Join(run.Hosts, ","),
		"-broker", ClientBrokerURL, "-state-dir", StateDir(SDKService) + "/sdk"}
	if run.NoTelemetry {
		argv = append(argv, "-no-telemetry")
	}
	// An application's process on a phone has no home directory. The SDK is
	// given its state directory and must need nothing else.
	env := []string{"SSL_CERT_FILE=" + CAPath, "HOME="}
	if err := Start(Service{Name: sdk.Name, Node: sdk.Node, Argv: argv, Env: env}); err != nil {
		return nil, err
	}
	err := Eventually(10*time.Second, func() error {
		if !Running(sdk.Name) {
			return nil
		}
		return sdk.readProxy()
	})
	if err == nil && !Running(sdk.Name) {
		err = fmt.Errorf("sdkclient exited: %s", tail(sdk.Log(), 1))
	}
	if err != nil {
		return nil, err
	}
	return sdk, nil
}

// CurrentSDK is a handle on the SDK host started by an earlier command, for
// making requests through its proxy.
func CurrentSDK() (*SDK, error) {
	sdk := &SDK{Name: SDKService, Node: "user"}
	if !Running(sdk.Name) {
		return nil, fmt.Errorf("%s is not running (start it with `lab sdk start`)", sdk.Name)
	}
	// The log holds every run; the proxy lines of the running one come last.
	return sdk, sdk.readProxy()
}

var sdkProxyLine = regexp.MustCompile(`(?m)^proxy ((?:http|socks5h)://\S+)$`)

// readProxy takes the proxy URLs from the two lines sdkclient prints first.
func (s *SDK) readProxy() error {
	s.HTTPProxy, s.SOCKSProxy = "", ""
	for _, match := range sdkProxyLine.FindAllStringSubmatch(s.Log(), -1) {
		if strings.HasPrefix(match[1], "http://") {
			s.HTTPProxy = match[1]
		} else {
			s.SOCKSProxy = match[1]
		}
	}
	if s.HTTPProxy == "" || s.SOCKSProxy == "" {
		return fmt.Errorf("%s has not printed its proxy yet", s.Name)
	}
	return nil
}

// ProxyAddr is the proxy's host and port without the credentials: what
// another process on the device could find out about it.
func (s *SDK) ProxyAddr() string {
	parsed, err := url.Parse(s.HTTPProxy)
	if err != nil {
		return ""
	}
	return parsed.Host
}

// Fetch makes one request through the SDK's proxy, the way an application's
// HTTP client would, and returns the body. An https URL goes through the
// proxy's HTTP CONNECT side and an http URL through its SOCKS5 side, which is
// the one that takes plain HTTP. The proxy is always handed the hostname.
func (s *SDK) Fetch(url string, timeout time.Duration) (string, error) {
	proxy := s.HTTPProxy
	if s.socksOnly || strings.HasPrefix(url, "http://") {
		proxy = s.SOCKSProxy
	}
	return FetchThrough(s.Node, proxy, url, timeout)
}

// OverSOCKS returns the same application with an HTTP client that uses the
// proxy's SOCKS5 side for every request, https URLs included.
func (s *SDK) OverSOCKS() *SDK {
	over := *s
	over.socksOnly = true
	return &over
}

// ExitIP returns the address a backend sees a request to it coming from: the
// user's own router when the SDK sends it direct, a relay's exit address when
// it is relayed. backend is a URL prefix such as "https://api.example".
func (s *SDK) ExitIP(backend string, timeout time.Duration) (string, error) {
	return s.Fetch(backend+"/ip", timeout)
}

// LookAtNetwork tells the SDK host to look at the machine's network again,
// which is what a platform's connectivity callback does for an application,
// and reports whether it found a different network than the last time.
func (s *SDK) LookAtNetwork() (changed bool, err error) {
	from := LogSize(s.Name)
	if err := Signal(s.Name, syscall.SIGHUP); err != nil {
		return false, err
	}
	err = Eventually(5*time.Second, func() error {
		log, err := ReadLog(s.Name, from)
		if err != nil {
			return err
		}
		switch {
		case strings.Contains(log, "network: changed"):
			changed = true
		case strings.Contains(log, "network: unchanged"):
		default:
			return fmt.Errorf("%s has not reported on the network yet", s.Name)
		}
		return nil
	})
	return changed, err
}

var sdkState = regexp.MustCompile(`(?m)^\[[0-9:]+\] state: (\w+)$`)

// State returns the state the SDK last reported: direct, connecting, relayed
// or failed. It is "" before the first report.
func (s *SDK) State() string {
	matches := sdkState.FindAllStringSubmatch(s.Log(), -1)
	if len(matches) == 0 {
		return ""
	}
	return matches[len(matches)-1][1]
}

// WaitState waits until the SDK's last reported state is the given one.
func (s *SDK) WaitState(state string, timeout time.Duration) error {
	return Eventually(timeout, func() error {
		if got := s.State(); got != state {
			return fmt.Errorf("the SDK reports state %q, want %q", got, state)
		}
		return nil
	})
}

var sdkConnectedVia = regexp.MustCompile(`(?m)^\[[0-9:]+\] connected via (\S+)`)

// Via returns the label of the relay the SDK's engine most recently reported
// being connected through, or "" if it has not connected.
func (s *SDK) Via() string {
	matches := sdkConnectedVia.FindAllStringSubmatch(s.Log(), -1)
	if len(matches) == 0 {
		return ""
	}
	return matches[len(matches)-1][1]
}

// WaitLog waits for text to appear in this run's log.
func (s *SDK) WaitLog(text string, timeout time.Duration) error {
	return WaitLog(s.Name, s.logStart, text, timeout)
}

// Log returns everything this run of the SDK host has printed.
func (s *SDK) Log() string {
	log, _ := ReadLog(s.Name, s.logStart)
	return log
}

// Stop ends the SDK host, which disconnects its relay connection first.
func (s *SDK) Stop() error { return Stop(s.Name) }

// TelemetryRecord is one line of the broker's telemetry log: an event a
// client reported, or the broker's own note of a client it saw on discovery.
type TelemetryRecord struct {
	ReceivedAt time.Time `json:"received_at"`
	Event      struct {
		Event     string `json:"event"`
		ClientID  string `json:"client_id"`
		SessionID string `json:"session_id"`
	} `json:"event"`
}

// TelemetrySince returns what the broker has written to its telemetry log
// since a moment. The broker writes the log a few seconds behind what it
// receives.
func TelemetrySince(since time.Time) ([]TelemetryRecord, error) {
	data, err := os.ReadFile(TelemetryPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var records []TelemetryRecord
	for _, line := range strings.Split(string(data), "\n") {
		var record TelemetryRecord
		// The last line may be half written.
		if json.Unmarshal([]byte(line), &record) != nil || record.ReceivedAt.Before(since) {
			continue
		}
		records = append(records, record)
	}
	return records, nil
}
