// SPDX-License-Identifier: MPL-2.0

// Command sdkclient is a headless host for the SDK core, for the network lab
// and for debugging. It wires sdkcore the way a mobile binding does (declared
// hosts, a mode, a broker, an installation key, a state directory), prints
// the loopback proxy endpoint, and runs until it is interrupted. Point any
// HTTP client at the printed proxy to send traffic through it:
//
//	sdkclient -hosts 'api.example.org,*.cdn.example.org' -state-dir ./state
//	curl -x "$proxy" https://api.example.org/
//
// The proxy URL it prints carries the credentials for this process. They are
// worthless once the process exits.
//
// A mobile binding feeds the SDK the platform's connectivity callbacks. This
// host has no such callback: it looks at the machine's network once at start,
// and again each time it receives SIGHUP. Send that signal after moving the
// machine to another network.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/openrung/openrung/sdkcore"
	"github.com/openrung/openrung/sdkcore/xrayrt"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		fmt.Fprintln(os.Stderr, "sdkclient:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	flags := flag.NewFlagSet("sdkclient", flag.ContinueOnError)
	hosts := flags.String("hosts", "", "declared hosts, comma-separated: exact names and *.suffix patterns")
	mode := flags.String("mode", string(sdkcore.ModeAuto), "auto, always or off")
	broker := flags.String("broker", "", "broker base URL; empty uses the built-in endpoints")
	stateDir := flags.String("state-dir", "", "private directory for the installation key and SDK state; empty keeps nothing and uses no key")
	noTelemetry := flags.Bool("no-telemetry", false, "report no connection outcomes to the broker")
	coreLog := flags.Bool("core-log", false, "also print the tunnel core's own log (names every destination; debugging only)")
	if err := flags.Parse(args); err != nil {
		return err
	}

	stamp := func(format string, a ...any) {
		fmt.Printf("[%s] %s\n", time.Now().Format("15:04:05"), fmt.Sprintf(format, a...))
	}
	if *coreLog {
		xrayrt.SetDebugLog(func(line string) { stamp("core: %s", line) })
	}

	sdk, err := sdkcore.New()
	if err != nil {
		return err
	}
	endpoint := sdk.Proxy()
	fmt.Printf("proxy %s\n", endpoint.HTTPURL())
	fmt.Printf("proxy %s\n", endpoint.SOCKS5URL())

	config := sdkcore.Config{
		Mode:      sdkcore.Mode(*mode),
		BrokerURL: *broker,
		StateDir:  *stateDir,
		OnState:   func(state sdkcore.State) { stamp("state: %s", state) },
		Log:       func(line string) { stamp("%s", line) },

		DisableTelemetry: *noTelemetry,
	}
	for _, host := range strings.Split(*hosts, ",") {
		if host = strings.TrimSpace(host); host != "" {
			config.Hosts = append(config.Hosts, host)
		}
	}
	if *stateDir != "" {
		config.Key = &fileKey{path: filepath.Join(*stateDir, "installation-key.pem")}
	}
	if err := sdk.Start(config); err != nil {
		return err
	}
	network := observeNetwork()
	if !network.Up {
		stamp("network: no default route, reported to the SDK as down")
	}
	sdk.UpdateNetworkState(network)

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	for sig := range signals {
		if sig != syscall.SIGHUP {
			break
		}
		// The SDK compares observations itself; the comparison here is only
		// for the line a person or the lab reads.
		observed := observeNetwork()
		if observed == network {
			stamp("network: unchanged")
		} else {
			stamp("network: changed")
		}
		network = observed
		sdk.UpdateNetworkState(observed)
	}
	signal.Stop(signals) // a second signal ends the process at once
	stamp("stopping")
	sdk.Stop()
	return nil
}
