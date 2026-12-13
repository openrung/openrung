// SPDX-License-Identifier: GPL-3.0-or-later

//go:build e2e && linux

package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"openrung/test/e2e/lab"
)

// The scenarios in this file are about an application that embeds the SDK
// (sdkcore). The application is the SDK's headless host, and a request the
// application makes to a backend is a request made through the SDK's loopback
// proxy. Each scenario asserts what the application and its backends would
// observe: whether a request succeeds, which address a backend sees it come
// from, and how many times a backend received it.
const (
	// The application's own backends, as it declares them to the SDK: one
	// exact name, and every name below a suffix.
	appAPI = "api.app.example"
	appCDN = "img.cdn.app.example"
	// A host the application also talks to and did not declare.
	otherHost = "www.elsewhere.example"
)

var appHosts = []string{appAPI, "*.cdn.app.example"}

// plainHTTP is a backend's plain-HTTP service on a port other than 80. The
// SDK never sends port 80 through a relay; plain HTTP anywhere else is
// carried like any other connection.
func plainHTTP(host string) string {
	return fmt.Sprintf("http://%s:%d", host, lab.AltHTTPPort)
}

// startSDK starts the application for the rest of the scenario.
func startSDK(t *testing.T, mode string) *lab.SDK {
	t.Helper()
	must(t, lab.Stop(lab.SDKService))
	sdk, err := lab.StartSDK(mode, appHosts...)
	must(t, err)
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("sdkclient log:\n%s", sdk.Log())
		}
		if err := sdk.Stop(); err != nil {
			t.Errorf("stop sdkclient: %v", err)
		}
	})
	return sdk
}

// exitsAt asserts that a request to a backend succeeds and that the backend
// sees it come from the given address.
func exitsAt(t *testing.T, sdk *lab.SDK, backend, want string) {
	t.Helper()
	got, err := sdk.ExitIP(backend, 30*time.Second)
	if err != nil {
		t.Fatalf("request to %s: %v", backend, err)
	}
	if got != want {
		t.Fatalf("request to %s exits at %s, want %s", backend, got, want)
	}
}

// exitsFromRelay asserts that a request to a backend succeeds and that the
// backend sees it come from the relay the SDK reports being connected
// through. It returns that relay's label.
func exitsFromRelay(t *testing.T, sdk *lab.SDK, backend string) string {
	t.Helper()
	// Long enough for a direct attempt to time out and for the engine to
	// find a relay, both of which can happen inside this one request.
	exit, err := sdk.ExitIP(backend, 60*time.Second)
	if err != nil {
		t.Fatalf("request to %s: %v", backend, err)
	}
	// The engine's "connected via" line may reach the log a moment after the
	// first relayed request has been answered.
	var via string
	err = lab.Eventually(5*time.Second, func() error {
		if via = sdk.Via(); via == "" || exit != lab.ExitAddr(via) {
			return fmt.Errorf("request to %s exits at %s; the SDK reports relay %q, whose exit address is %q", backend, exit, via, lab.ExitAddr(via))
		}
		return nil
	})
	must(t, err)
	return via
}

// fails asserts that a request to a backend fails.
func fails(t *testing.T, sdk *lab.SDK, url string) {
	t.Helper()
	if body, err := sdk.Fetch(url, 30*time.Second); err == nil {
		t.Fatalf("request to %s succeeded with %q, want it to fail", url, body)
	}
}

// settle gives something that must not happen the time to happen, before a
// scenario asserts that it did not.
func settle() { time.Sleep(2 * time.Second) }

// saw returns what a backend has received since a point in the internet
// stand-in's log, one "hello from <address>" per TLS connection and one
// "request <method> <url> from <address>" per HTTP request.
func saw(t *testing.T, host string, since int64) []string {
	t.Helper()
	seen, err := lab.BackendSaw(host, since)
	must(t, err)
	lines := make([]string, len(seen))
	for i, one := range seen {
		lines[i] = strings.Join(strings.Fields(one.Kind+" "+one.Request+" from "+one.From), " ")
	}
	return lines
}

func wantSaw(t *testing.T, host string, since int64, want ...string) {
	t.Helper()
	if got := saw(t, host, since); !slices.Equal(got, want) {
		t.Fatalf("backend %s received\n  %s\nwant\n  %s", host, strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

// forwardedTo returns the connections to a host that the relays' own logs
// show them forwarding since a mark.
func forwardedTo(t *testing.T, mark lab.RelayMark, host string) []string {
	t.Helper()
	all, err := mark.Forwarded()
	must(t, err)
	var to []string
	for _, line := range all {
		if strings.Contains(line, " "+host+":") {
			to = append(to, line)
		}
	}
	return to
}

// watchForRelaySession starts watching, from outside the application, for
// any sign of a relay session. Call it before the application starts.
func watchForRelaySession(t *testing.T) lab.RelayMark {
	t.Helper()
	must(t, lab.ForgetFlows("gw-user"))
	return lab.MarkRelays()
}

// noRelaySession asserts that the application opened no relay session since
// the watch began, without asking the application: no relay's log shows a
// forwarded connection, and the user's router carried nothing to the broker,
// the relay hub or a relay.
func noRelaySession(t *testing.T, watch lab.RelayMark) {
	t.Helper()
	settle()
	forwarded, err := watch.Forwarded()
	must(t, err)
	if len(forwarded) > 0 {
		t.Fatalf("relays forwarded traffic:\n  %s", strings.Join(forwarded, "\n  "))
	}
	flows, err := lab.Flows("gw-user")
	must(t, err)
	for _, addr := range []string{lab.BrokerAddr, lab.HubAddr, lab.HubAltAddr, lab.RelayAAddr, lab.RelayBAddr, lab.RelayFAddr} {
		if strings.Contains(flows, "dst="+addr+" ") {
			t.Fatalf("the user's router carried a connection to %s:\n%s", addr, flows)
		}
	}
}

// refuseBackends makes the user's network refuse the internet stand-in, and
// so every backend, on the given TCP ports. Name resolution keeps working.
func refuseBackends(t *testing.T, action lab.Action, ports ...int) {
	t.Helper()
	for _, port := range ports {
		_, err := lab.Block("gw-user", lab.Match{Dst: lab.InetAddr, Proto: "tcp", Port: port}, action)
		must(t, err)
	}
}

// The application's backends are reachable. Every request goes direct, over
// both sides of the proxy, and the SDK never contacts the broker or a relay.
func TestSDKBackendReachable(t *testing.T) {
	scenario(t)
	watch := watchForRelaySession(t)
	sdk := startSDK(t, lab.SDKAuto)

	for _, backend := range []string{"https://" + appAPI, "http://" + appAPI, "https://" + appCDN, "https://" + otherHost} {
		exitsAt(t, sdk, backend, lab.GwUserAddr)
	}
	noRelaySession(t, watch)
	if state := sdk.State(); state != "direct" {
		t.Fatalf("the SDK reports state %q, want direct", state)
	}
}

// The user's network refuses the application's backends, silently or with an
// explicit rejection. The direct connection never opens, so nothing was sent
// on it, and the very request that met the refusal is carried through a
// relay: the application sees it succeed.
func TestSDKNetworkRefusesBackend(t *testing.T) {
	for _, action := range []lab.Action{lab.Drop, lab.Reset, lab.Unreachable} {
		t.Run(string(action), func(t *testing.T) {
			scenario(t)
			refuseBackends(t, action, 443)
			relays := lab.MarkRelays()
			sdk := startSDK(t, lab.SDKAuto)

			via := exitsFromRelay(t, sdk, "https://"+appAPI)
			// Another declared host meets the refusal for itself, this time
			// through the proxy's SOCKS5 side.
			exitsFromRelay(t, sdk.OverSOCKS(), "https://"+appCDN)
			if state := sdk.State(); state != "relayed" {
				t.Fatalf("the SDK reports state %q, want relayed", state)
			}
			for _, host := range []string{appAPI, appCDN} {
				if len(forwardedTo(t, relays, host)) == 0 {
					t.Fatalf("no relay's log shows a connection to %s, though the SDK reports relay %s", host, via)
				}
			}
		})
	}
}

// A declared backend's answer never arrives on the direct path: the user's
// network lets the connection open and the request out and discards what
// comes back, or the backend itself takes the request and says nothing.
// Silence does not tell the SDK whether the backend acted on what it
// received, so what happens to the connection depends on what was sent.
func TestSDKAnswerNeverArrives(t *testing.T) {
	causes := []struct {
		name    string
		arrange func(t *testing.T, port int)
	}{
		{"network discards replies", func(t *testing.T, port int) {
			_, err := lab.Block("gw-user", lab.Match{Dst: lab.InetAddr, Proto: "tcp", Port: port}, lab.NoReply)
			must(t, err)
		}},
		{"backend stays silent", func(t *testing.T, _ int) {
			must(t, lab.BreakBackend(appAPI, lab.GwUserAddr, lab.Silent))
		}},
	}
	for _, cause := range causes {
		// A plain-HTTP request went out in full, to a port where plain HTTP
		// may be relayed. It is never sent again: the application gets an
		// error, the backend received the request exactly once, and only the
		// application's next request uses a relay.
		t.Run(cause.name+"/plain HTTP", func(t *testing.T) {
			scenario(t)
			cause.arrange(t, lab.AltHTTPPort)
			sdk := startSDK(t, lab.SDKAuto)
			seen, relays := lab.LogSize("internet"), lab.MarkRelays()
			request := "request GET " + plainHTTP(appAPI) + "/ip from "

			fails(t, sdk, plainHTTP(appAPI)+"/ip")
			settle()
			wantSaw(t, appAPI, seen, request+lab.GwUserAddr)
			if forwarded := forwardedTo(t, relays, appAPI); len(forwarded) > 0 {
				t.Fatalf("the failed request also went through a relay: %v", forwarded)
			}

			via := exitsFromRelay(t, sdk, plainHTTP(appAPI))
			wantSaw(t, appAPI, seen, request+lab.GwUserAddr, request+lab.ExitAddr(via))
		})

		// Over TLS only a ClientHello went out, which commits a backend to
		// nothing. It is sent again through a relay and the same request
		// succeeds: the application sees one slow connection, and the
		// backend one request.
		t.Run(cause.name+"/TLS", func(t *testing.T) {
			scenario(t)
			cause.arrange(t, 443)
			sdk := startSDK(t, lab.SDKAuto)
			seen := lab.LogSize("internet")

			via := exitsFromRelay(t, sdk, "https://"+appAPI)
			wantSaw(t, appAPI, seen,
				"hello from "+lab.GwUserAddr,
				"hello from "+lab.ExitAddr(via),
				"request GET https://"+appAPI+"/ip from "+lab.ExitAddr(via))
		})
	}
}

// A declared backend answers the application's ClientHello with the start of
// its own handshake and then resets the connection. Bytes from the backend
// have reached the application, so the connection cannot continue anywhere
// else: the application gets an error and nothing is sent again. The host is
// remembered, and the application's next connection uses a relay.
func TestSDKBackendResetsMidHandshake(t *testing.T) {
	scenario(t)
	must(t, lab.BreakBackend(appAPI, lab.GwUserAddr, lab.HalfHandshake))
	sdk := startSDK(t, lab.SDKAuto)
	seen, relays := lab.LogSize("internet"), lab.MarkRelays()

	fails(t, sdk, "https://"+appAPI+"/ip")
	settle()
	wantSaw(t, appAPI, seen, "hello from "+lab.GwUserAddr)
	if forwarded := forwardedTo(t, relays, appAPI); len(forwarded) > 0 {
		t.Fatalf("the failed connection was also opened through a relay: %v", forwarded)
	}

	via := exitsFromRelay(t, sdk, "https://"+appAPI)
	wantSaw(t, appAPI, seen,
		"hello from "+lab.GwUserAddr,
		"hello from "+lab.ExitAddr(via),
		"request GET https://"+appAPI+"/ip from "+lab.ExitAddr(via))
}

// The user's network refuses a host the application did not declare. The SDK
// has a relay connection up, because a declared backend needed one, and still
// the undeclared host is not carried through it: the request fails.
func TestSDKUndeclaredHostRefused(t *testing.T) {
	scenario(t)
	refuseBackends(t, lab.Reset, 443)
	sdk := startSDK(t, lab.SDKAuto)
	exitsFromRelay(t, sdk, "https://"+appAPI)
	seen, relays := lab.LogSize("internet"), lab.MarkRelays()

	fails(t, sdk, "https://"+otherHost+"/ip")
	fails(t, sdk, "https://"+otherHost+"/ip")
	settle()
	if forwarded := forwardedTo(t, relays, otherHost); len(forwarded) > 0 {
		t.Fatalf("an undeclared host was relayed: %v", forwarded)
	}
	wantSaw(t, otherHost, seen)
	exitsFromRelay(t, sdk, "https://"+appAPI)
}

// Another process on the device finds the SDK's proxy port and tries to use
// it, with no credentials or with wrong ones. It is refused on both sides of
// the proxy, for declared and undeclared hosts alike, before the proxy opens
// any connection for it.
func TestSDKProxyRequiresCredentials(t *testing.T) {
	scenario(t)
	sdk := startSDK(t, lab.SDKAuto)
	must(t, lab.ForgetFlows("gw-user"))

	addr := sdk.ProxyAddr()
	for _, proxy := range []string{"http://" + addr, "socks5h://" + addr, "http://app:secret@" + addr, "socks5h://app:secret@" + addr} {
		for _, host := range []string{appAPI, otherHost} {
			if body, err := lab.FetchThrough("user", proxy, "https://"+host+"/ip", 10*time.Second); err == nil {
				t.Fatalf("%s reached through %s without the proxy's credentials: %q", host, proxy, body)
			}
		}
	}
	// Not even a name lookup left the device for those requests.
	flows, err := lab.Flows("gw-user")
	must(t, err)
	if strings.Contains(flows, "dst=") {
		t.Fatalf("the proxy opened connections for a client without credentials:\n%s", flows)
	}
	exitsAt(t, sdk, "https://"+appAPI, lab.GwUserAddr)
}

// The user's network refuses a declared backend and the address of every
// relay, but not a CDN. The SDK's engine gives up on the relays' own
// addresses and reaches the Foundation relay through its CDN front; the
// request leaves from that relay.
func TestSDKWSSFallbackThroughFront(t *testing.T) {
	for _, action := range []lab.Action{lab.Drop, lab.Reset} {
		t.Run(string(action), func(t *testing.T) {
			scenario(t)
			wssRelay(t)
			// In the lab the front and every backend are the same stand-in on
			// port 443, so the backend is refused on its other plain-HTTP port
			// and requested there. (Port 80 would not do: it is never relayed.)
			refuseBackends(t, action, lab.AltHTTPPort)
			for _, addr := range []string{lab.RelayAAddr, lab.RelayBAddr, lab.HubAddr, lab.HubAltAddr, lab.RelayFAddr} {
				_, err := lab.Block("gw-user", lab.Match{Dst: addr, Proto: "tcp"}, action)
				must(t, err)
			}
			edgeLog := lab.LogSize("internet")
			sdk := startSDK(t, lab.SDKAuto)

			// Working through the refused relays can take the engine longer
			// than the SDK lets one connection wait for a relay, so early
			// requests may fail; the application keeps asking.
			var exit string
			err := lab.Eventually(3*time.Minute, func() (err error) {
				exit, err = sdk.ExitIP(plainHTTP(appAPI), 40*time.Second)
				return err
			})
			must(t, err)
			if exit != lab.RelayFAddr {
				t.Fatalf("request exits at %s, want %s's address %s", exit, lab.FoundationRelay, lab.RelayFAddr)
			}
			must(t, sdk.WaitLog("connected through WSS front "+lab.WSSFrontID, 5*time.Second))
			if log, _ := lab.ReadLog("internet", edgeLog); !strings.Contains(log, "lab edge: "+lab.WSSFrontHost) {
				t.Fatalf("the front saw no WebSocket request; internet log:\n%s", log)
			}
		})
	}
}

// The relay that carries the application's traffic dies. The application's
// own connections are the first to see it: they fail through the relay, the
// SDK reports that to the engine, and the engine checks the relay at once
// instead of on its next regular health check. It then moves to another relay
// and later requests succeed through that one.
//
// The limit is what makes this a test of that report. Left to the regular
// interval, three failed health checks alone take longer than it allows.
func TestSDKRelayDiesMidSession(t *testing.T) {
	scenario(t)
	sdk := startSDK(t, lab.SDKAlways)
	first := exitsFromRelay(t, sdk, "https://"+appAPI)

	must(t, lab.Kill(first))
	err := lab.Eventually(40*time.Second, func() error {
		if _, err := sdk.ExitIP("https://"+appAPI, 20*time.Second); err != nil {
			return err
		}
		if sdk.Via() == first {
			return errStillOn(first)
		}
		return nil
	})
	must(t, err)
	if second := exitsFromRelay(t, sdk, "https://"+appAPI); second == first {
		t.Fatalf("requests still leave through %s, which is dead", first)
	}
}

// The user's home network refuses a declared backend, so the application's
// requests use a relay. Then the user moves to another access network that
// does not refuse it. What the old network refused says nothing about the new
// one: the application's next request goes direct again.
func TestSDKUserChangesNetwork(t *testing.T) {
	scenario(t)
	refuseBackends(t, lab.Reset, 443)
	sdk := startSDK(t, lab.SDKAuto)
	exitsFromRelay(t, sdk, "https://"+appAPI)

	// The default route moves to the second uplink and the first goes dark;
	// the application learns of it the way a platform would tell it.
	// Restoring the lab puts the route back.
	must(t, lab.In("user", "ip", "route", "replace", "default", "via", "10.20.0.1", "dev", "eth1"))
	must(t, lab.SetLinkDown("user", true))
	changed, err := sdk.LookAtNetwork()
	must(t, err)
	if !changed {
		t.Fatalf("the application was told to look at the network and saw no change")
	}
	relays := lab.MarkRelays()

	exitsAt(t, sdk, "https://"+appAPI, lab.GwMobileAddr)
	settle()
	if forwarded := forwardedTo(t, relays, appAPI); len(forwarded) > 0 {
		t.Fatalf("the backend was still relayed on the new network: %v", forwarded)
	}
}

// The application asks for its backends to be relayed always. A declared
// host goes through a relay although its direct path works; a host that was
// not declared still goes direct.
func TestSDKModeAlways(t *testing.T) {
	scenario(t)
	relays := lab.MarkRelays()
	sdk := startSDK(t, lab.SDKAlways)

	exitsFromRelay(t, sdk, "https://"+appAPI)
	exitsFromRelay(t, sdk.OverSOCKS(), "https://"+appCDN)
	exitsAt(t, sdk, "https://"+otherHost, lab.GwUserAddr)
	exitsAt(t, sdk, "http://"+otherHost, lab.GwUserAddr)
	if forwarded := forwardedTo(t, relays, otherHost); len(forwarded) > 0 {
		t.Fatalf("an undeclared host was relayed: %v", forwarded)
	}
}

// The application also makes plain-HTTP requests to port 80 of a declared
// backend. A relay could read and alter those, so the SDK never carries them
// through one, whatever it does with the same backend's other connections.
func TestSDKPlainHTTPPortIsNeverRelayed(t *testing.T) {
	request := "request GET http://" + appAPI + "/ip from " + lab.GwUserAddr
	// direct asserts that a plain-HTTP request to the backend leaves from the
	// user's own address and that no relay has forwarded a connection to the
	// backend's port 80, while the backend's TLS connections are relayed
	// before it and after it.
	direct := func(t *testing.T, sdk *lab.SDK, relays lab.RelayMark) {
		t.Helper()
		exitsFromRelay(t, sdk, "https://"+appAPI)
		seen := lab.LogSize("internet")
		exitsAt(t, sdk, "http://"+appAPI, lab.GwUserAddr)
		wantSaw(t, appAPI, seen, request)
		exitsFromRelay(t, sdk, "https://"+appAPI)
		for _, forwarded := range forwardedTo(t, relays, appAPI) {
			if strings.HasSuffix(forwarded, ":80") {
				t.Fatalf("a relay forwarded plain HTTP: %s", forwarded)
			}
		}
	}

	// Mode always relays every other connection to the backend.
	t.Run("always", func(t *testing.T) {
		scenario(t)
		relays := lab.MarkRelays()
		direct(t, startSDK(t, lab.SDKAlways), relays)
	})

	// In mode auto the backend's direct path has failed on this network, so
	// its other connections use a relay.
	t.Run("auto, backend relayed", func(t *testing.T) {
		scenario(t)
		refuseBackends(t, lab.Reset, 443)
		relays := lab.MarkRelays()
		direct(t, startSDK(t, lab.SDKAuto), relays)
	})

	// The user's network refuses port 80 itself. The request fails however
	// often it is tried, and its failure is not taken as a sign that the
	// backend needs a relay: no relay session is opened, and the backend's
	// TLS connections stay direct.
	t.Run("auto, port 80 refused", func(t *testing.T) {
		scenario(t)
		watch := watchForRelaySession(t)
		refuseBackends(t, lab.Reset, 80)
		sdk := startSDK(t, lab.SDKAuto)

		fails(t, sdk, "http://"+appAPI+"/ip")
		fails(t, sdk, "http://"+appAPI+"/ip")
		exitsAt(t, sdk, "https://"+appAPI, lab.GwUserAddr)
		noRelaySession(t, watch)
		if state := sdk.State(); state != "direct" {
			t.Fatalf("the SDK reports state %q, want direct", state)
		}
	})
}

// The application switches the SDK off. A declared backend that the user's
// network refuses stays unreachable however often it is tried, and the SDK
// contacts neither the broker nor a relay; everything else goes direct.
func TestSDKModeOff(t *testing.T) {
	scenario(t)
	watch := watchForRelaySession(t)
	refuseBackends(t, lab.Reset, 443)
	sdk := startSDK(t, lab.SDKOff)

	fails(t, sdk, "https://"+appAPI+"/ip")
	fails(t, sdk, "https://"+appAPI+"/ip")
	exitsAt(t, sdk, "http://"+appAPI, lab.GwUserAddr)
	noRelaySession(t, watch)
}

// The application's process has no home directory, as on a phone, and it is
// started three times. The first time it has turned the SDK's telemetry off:
// its backend is relayed all the same, and the broker hears of no client and
// no event. The second and third times telemetry is on, and the broker sees
// two sessions of one client: the SDK keeps its client ID with the rest of
// its state.
func TestSDKTelemetryOffAndOneClientAcrossStarts(t *testing.T) {
	scenario(t)
	since := time.Now()
	for i, run := range []lab.SDKRun{{NoTelemetry: true}, {Restart: true}, {Restart: true}} {
		run.Mode, run.Hosts = lab.SDKAlways, appHosts
		must(t, lab.Stop(lab.SDKService))
		sdk, err := lab.StartSDKRun(run)
		must(t, err)
		t.Cleanup(func() {
			if t.Failed() {
				t.Logf("sdkclient log, start %d:\n%s", i+1, sdk.Log())
			}
			_ = lab.Stop(lab.SDKService)
		})
		exitsFromRelay(t, sdk, "https://"+appAPI)
		must(t, sdk.Stop())
	}

	// A session ends with connection_ended. Once the broker has written two
	// of them, everything an earlier start sent has been written too.
	var clients, sessions map[string]bool
	must(t, lab.Eventually(30*time.Second, func() error {
		records, err := lab.TelemetrySince(since)
		if err != nil {
			return err
		}
		clients, sessions = map[string]bool{}, map[string]bool{}
		ended := 0
		for _, record := range records {
			clients[record.Event.ClientID] = true
			sessions[record.Event.SessionID] = true
			if record.Event.Event == "connection_ended" {
				ended++
			}
		}
		if ended < 2 {
			return fmt.Errorf("the broker has recorded the end of %d session(s), want 2", ended)
		}
		return nil
	}))
	if len(sessions) != 2 {
		t.Errorf("the broker recorded %d session(s), want the 2 that had telemetry on", len(sessions))
	}
	if len(clients) != 1 {
		t.Errorf("the broker recorded %d client(s) for one installation: %v", len(clients), clients)
	}
}

// The application stops while its network refuses the broker, so the SDK
// cannot report how the session ended. The report waits in the SDK's state
// directory, and the broker receives it after the application has been
// started again on a network that reaches the broker: both sessions' ends are
// recorded, the first one's by the second process.
func TestSDKTelemetryWaitsForTheBroker(t *testing.T) {
	scenario(t)
	since := time.Now()
	start := func(run lab.SDKRun) *lab.SDK {
		run.Mode, run.Hosts = lab.SDKAlways, appHosts
		must(t, lab.Stop(lab.SDKService))
		sdk, err := lab.StartSDKRun(run)
		must(t, err)
		t.Cleanup(func() {
			if t.Failed() {
				t.Logf("sdkclient log:\n%s", sdk.Log())
			}
			_ = lab.Stop(lab.SDKService)
		})
		exitsFromRelay(t, sdk, "https://"+appAPI)
		return sdk
	}

	sdk := start(lab.SDKRun{})
	reachBroker, err := lab.Block("gw-user", lab.Match{Dst: lab.BrokerAddr, Proto: "tcp", Port: 8080}, lab.Reset)
	must(t, err)
	must(t, sdk.Stop())
	queue := filepath.Join(lab.StateDir(lab.SDKService), "sdk", "telemetry", "openrung-telemetry-outbox.jsonl")
	kept, err := os.ReadFile(queue)
	must(t, err)
	if !strings.Contains(string(kept), "connection_ended") {
		t.Fatalf("the end of the session is not in the SDK's state directory:\n%s", kept)
	}
	must(t, reachBroker())

	must(t, start(lab.SDKRun{Restart: true}).Stop())
	sessions := map[string]bool{}
	must(t, lab.Eventually(30*time.Second, func() error {
		records, err := lab.TelemetrySince(since)
		if err != nil {
			return err
		}
		for _, record := range records {
			if record.Event.Event == "connection_ended" {
				sessions[record.Event.SessionID] = true
			}
		}
		if len(sessions) < 2 {
			return fmt.Errorf("the broker has recorded the end of %d session(s), want 2", len(sessions))
		}
		return nil
	}))
	if left, err := os.ReadFile(queue); err != nil || len(left) != 0 {
		t.Errorf("the SDK still keeps reports the broker accepted (%v):\n%s", err, left)
	}
}
