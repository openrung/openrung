// SPDX-License-Identifier: GPL-3.0-or-later

package relayruntime

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
	"time"
)

func usageTestConfigInput() XrayConfigInput {
	return XrayConfigInput{
		ListenHost:        "127.0.0.1",
		ListenPort:        24443,
		APIPort:           10085,
		Flow:              "xtls-rprx-vision",
		Dest:              "www.cloudflare.com:443",
		ServerName:        "www.cloudflare.com",
		RealityPrivateKey: "private",
		ShortID:           "0123456789abcdef",
	}
}

// UsageStats adds the stats service and exactly the counters Usage reads;
// without it the management API stays user management only.
func TestBuildXrayConfigUsageStats(t *testing.T) {
	render := func(input XrayConfigInput) map[string]any {
		t.Helper()
		raw, err := BuildXrayConfig(input)
		if err != nil {
			t.Fatalf("build config: %v", err)
		}
		var cfg map[string]any
		if err := json.Unmarshal(raw, &cfg); err != nil {
			t.Fatalf("decode config: %v", err)
		}
		return cfg
	}

	plain := render(usageTestConfigInput())
	if _, ok := plain["stats"]; ok {
		t.Fatal("stats rendered without UsageStats")
	}
	if _, ok := plain["policy"]; ok {
		t.Fatal("policy rendered without UsageStats")
	}
	if got := plain["api"].(map[string]any)["services"]; !reflect.DeepEqual(got, []any{"HandlerService"}) {
		t.Fatalf("services without UsageStats = %v", got)
	}

	input := usageTestConfigInput()
	input.UsageStats = true
	counted := render(input)
	if got := counted["api"].(map[string]any)["services"]; !reflect.DeepEqual(got, []any{"HandlerService", "StatsService"}) {
		t.Fatalf("services with UsageStats = %v", got)
	}
	if _, ok := counted["stats"]; !ok {
		t.Fatal("stats missing with UsageStats")
	}
	policy := counted["policy"].(map[string]any)
	wantPolicy := map[string]any{
		"levels": map[string]any{"0": map[string]any{"statsUserOnline": true}},
		"system": map[string]any{"statsInboundUplink": true, "statsInboundDownlink": true},
	}
	if !reflect.DeepEqual(policy, wantPolicy) {
		t.Fatalf("policy = %v, want %v", policy, wantPolicy)
	}

	// Without the management inbound there is nothing to read counters
	// through, so UsageStats alone renders none.
	input.APIPort = 0
	input.ClientID = "11111111-2222-4333-8444-555555555555"
	if _, ok := render(input)["stats"]; ok {
		t.Fatal("stats rendered without the management API")
	}
}

// Usage turns the two subcommands' output into labels and totals: stat names
// are stripped to the user label, a counter printed as a string or omitted
// (zero) is read, and other inbounds' counters are ignored.
func TestXrayAPIUsageParsesOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stand-in")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "xray")
	script := `#!/bin/sh
case "$2" in
statsgetallonlineusers)
  echo '{"users":["user>>>lease-abc>>>online","user>>>cred-20260917T140000Z>>>online"]}' ;;
statsquery)
  echo 'diagnostic line'
  echo '{"stat":[{"name":"inbound>>>vless-reality-in>>>traffic>>>uplink","value":"1200"},{"name":"inbound>>>vless-reality-in>>>traffic>>>downlink","value":3400},{"name":"inbound>>>api-in>>>traffic>>>uplink","value":9}]}' ;;
esac
`
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatalf("write stand-in: %v", err)
	}
	api := &XrayAPI{Path: path, Addr: "127.0.0.1:10085"}
	usage, err := api.Usage(context.Background())
	if err != nil {
		t.Fatalf("Usage: %v", err)
	}
	want := XrayUsage{Online: []string{"lease-abc", "cred-20260917T140000Z"}, BytesUp: 1200, BytesDown: 3400}
	if !reflect.DeepEqual(usage, want) {
		t.Fatalf("usage = %+v, want %+v", usage, want)
	}
}

// Against the real binary: xray accepts the UsageStats config, and both
// readings succeed on an idle relay. Runs only where xray is installed.
func TestXrayAPIUsageOnRunningXray(t *testing.T) {
	xrayPath := requireXray(t)
	keys, err := GenerateRealityKeyPair(xrayPath)
	if err != nil {
		t.Fatalf("generate Reality keys: %v", err)
	}
	apiPort := freeLoopbackPort(t)
	input := usageTestConfigInput()
	input.ListenPort = freeLoopbackPort(t)
	input.APIPort = apiPort
	input.UsageStats = true
	input.RealityPrivateKey = keys.PrivateKey
	config, err := BuildXrayConfig(input)
	if err != nil {
		t.Fatalf("build config: %v", err)
	}
	dir := t.TempDir()
	configPath := filepath.Join(dir, "xray.json")
	if err := os.WriteFile(configPath, config, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := NewXrayCommand(ctx, xrayPath, "run", "-config", configPath)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start xray: %v", err)
	}
	defer func() { cancel(); _ = cmd.Wait() }()

	api := &XrayAPI{Path: xrayPath, Addr: net.JoinHostPort("127.0.0.1", fmt.Sprint(apiPort)), Dir: dir, Timeout: 3 * time.Second}
	var usage XrayUsage
	deadline := time.Now().Add(10 * time.Second)
	for {
		usage, err = api.Usage(ctx)
		if err == nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("Usage on a running xray: %v", err)
	}
	if len(usage.Online) != 0 || usage.BytesUp != 0 || usage.BytesDown != 0 {
		t.Fatalf("idle relay usage = %+v", usage)
	}
}
