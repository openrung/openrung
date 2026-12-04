package relayruntime

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
)

const (
	// IdentitySeedEnvironmentVariable carries the relay's long-lived Ed25519
	// identity seed. Xray never needs it, so every Xray subprocess is launched
	// without the relay's OPENRUNG_* environment namespace.
	IdentitySeedEnvironmentVariable = "OPENRUNG_IDENTITY_SEED"

	openRungEnvironmentVariablePrefix = "OPENRUNG_"

	// DefaultMaxSessions and DefaultMaxMbps are advertised capacity hints. The
	// relay does not enforce them directly; the broker uses them when ranking
	// candidates. Keep every relay surface on these shared defaults so the CLI
	// and embeddable volunteer engine cannot drift apart.
	DefaultMaxSessions = 75
	DefaultMaxMbps     = 100
)

// XrayInboundTag names the relay's public VLESS+Reality inbound. Runtime user
// management (XrayAPI) addresses that inbound by this tag, so it is fixed.
const XrayInboundTag = "vless-reality-in"

// xrayAPIInboundTag names the loopback dokodemo inbound that carries xray's
// own gRPC management API when XrayConfigInput.APIPort is set.
const xrayAPIInboundTag = "api-in"

// xrayBlockOutboundTag names the blackhole outbound the egress guard routes
// refused destinations to.
const xrayBlockOutboundTag = "block"

// xrayDirectOutboundTag names the freedom outbound.
const xrayDirectOutboundTag = "direct"

// credentialEmailPrefix prefixes the rotating shared credentials' labels.
const credentialEmailPrefix = "cred-"

// egressGuardCIDRs are destinations a relay never dials on a client's behalf:
// its own loopback (where the management API listens), the unspecified
// addresses (which the kernel treats as loopback), and the private,
// link-local and CGNAT ranges of whatever network the relay host sits in
// (cloud metadata services live in link-local space). Clients of a public
// relay have no legitimate reason to reach any of these through it. xray
// matches IPv4-mapped IPv6 destinations as their IPv4 address (and rejects a
// mapped CIDR outright), so the IPv4 entries cover that spelling too.
var egressGuardCIDRs = []string{
	"127.0.0.0/8",
	"::1/128",
	"0.0.0.0/8",
	"::/128",
	"10.0.0.0/8",
	"172.16.0.0/12",
	"192.168.0.0/16",
	"100.64.0.0/10",
	"169.254.0.0/16",
	"fe80::/10",
	"fc00::/7",
}

// p2pBlockPorts are destination ports a relay refuses whatever the payload:
// the BitTorrent peer and tracker defaults and Xunlei's peer port ladder.
const p2pBlockPorts = "6881-6889,6969,51413,13861,23861,33861,43861,53861,63861"

// p2pBlockDomains are Xunlei (Thunder) service domains, which carry its
// peer-to-peer downloads and their coordination. Plain "domain:" matches (the
// domain and every subdomain) need no geosite asset, which the desktop
// volunteer relay's bare xray does not ship.
var p2pBlockDomains = []string{"domain:xunlei.com", "domain:sandai.net", "domain:xbase.cloud"}

type XrayConfigInput struct {
	ListenHost string
	ListenPort int
	// ClientID is the static VLESS credential baked into the config. It may
	// be empty only when APIPort is set: the relay then admits nobody until
	// it adds credentials at runtime through the management API.
	ClientID string
	// APIPort, when non-zero, enables xray's management API (HandlerService
	// and RoutingService, for runtime user and per-client routing changes —
	// nothing more is exposed) on a loopback
	// inbound at 127.0.0.1:APIPort. Zero renders today's static single-client
	// config with no API surface at all.
	APIPort int
	// GatedLeases is set when each access lease's traffic is to leave through
	// its own per-client outbound and routing rule (XrayAPI.AddClientEgress).
	// The config then routes only the shared credentials to the direct
	// outbound and makes the blackhole the default, so a lease user without
	// its rule reaches nothing. That covers a lease that was removed while a
	// connection it authenticated is still open: xray does not close such a
	// connection, and a multiplexed one can open new streams. Needs APIPort
	// and no static ClientID.
	GatedLeases bool
	// disableEgressGuard drops the routing rules that stop a client from
	// reaching the relay host's own loopback, private and link-local
	// destinations — and, with APIPort set, the management port on any
	// address. Test-only: it exists so the end-to-end test can prove both
	// that the tunnel works and that the guard is what blocks the attack.
	// The peer-to-peer block stays in place either way.
	disableEgressGuard bool
	Flow               string
	Dest               string
	ServerName         string
	RealityPrivateKey  string
	ShortID            string
}

type RealityKeyPair struct {
	PrivateKey string
	PublicKey  string
}

func BuildXrayConfig(input XrayConfigInput) ([]byte, error) {
	if input.ListenHost == "" {
		input.ListenHost = "::"
	}
	if input.ListenPort < 1 || input.ListenPort > 65535 {
		return nil, errors.New("listen port must be between 1 and 65535")
	}
	if input.ClientID == "" && input.APIPort == 0 {
		return nil, errors.New("client ID is required")
	}
	if input.APIPort < 0 || input.APIPort > 65535 {
		return nil, errors.New("api port must be between 0 and 65535")
	}
	if input.APIPort != 0 && input.APIPort == input.ListenPort {
		return nil, errors.New("api port must differ from the listen port")
	}
	if input.GatedLeases && (input.APIPort == 0 || input.ClientID != "") {
		return nil, errors.New("gated leases need the management API and no static client ID")
	}
	if input.Flow == "" {
		return nil, errors.New("flow is required")
	}
	if input.Dest == "" {
		return nil, errors.New("reality dest is required")
	}
	if input.ServerName == "" {
		return nil, errors.New("server name is required")
	}
	if input.RealityPrivateKey == "" {
		return nil, errors.New("reality private key is required")
	}
	if input.ShortID == "" {
		return nil, errors.New("short ID is required")
	}

	// An empty list (not null) keeps xray's VLESS validator well-formed while
	// every credential arrives through the management API.
	clients := []any{}
	if input.ClientID != "" {
		clients = append(clients, map[string]any{
			"id":   input.ClientID,
			"flow": input.Flow,
		})
	}
	cfg := map[string]any{
		"log": map[string]any{
			"loglevel": "warning",
		},
		"inbounds": []any{
			map[string]any{
				"tag":      XrayInboundTag,
				"listen":   input.ListenHost,
				"port":     input.ListenPort,
				"protocol": "vless",
				"settings": map[string]any{
					"clients":    clients,
					"decryption": "none",
				},
				"streamSettings": map[string]any{
					"network":  "tcp",
					"security": "reality",
					"realitySettings": map[string]any{
						"show":        false,
						"dest":        input.Dest,
						"xver":        0,
						"serverNames": []string{input.ServerName},
						"privateKey":  input.RealityPrivateKey,
						"shortIds":    []string{input.ShortID},
					},
				},
				"sniffing": map[string]any{
					"enabled":      true,
					"destOverride": []string{"http", "tls", "quic"},
				},
			},
		},
	}
	// xray sends what no routing rule matches to the first outbound.
	direct := map[string]any{"tag": xrayDirectOutboundTag, "protocol": "freedom"}
	block := map[string]any{"tag": xrayBlockOutboundTag, "protocol": "blackhole"}
	if input.GatedLeases {
		cfg["outbounds"] = []any{block, direct}
	} else {
		cfg["outbounds"] = []any{direct, block}
	}
	// The egress guard. A relay's only outbound is freedom, which dials
	// whatever a client asks for — including the relay host itself. Domain
	// destinations are resolved so the IP rule sees the address that will be
	// dialed (IPIfNonMatch), and the management port is refused on every
	// address by number, which no name resolution can route around: that rule
	// alone makes the API unreachable from the data plane.
	var rules []any
	if !input.disableEgressGuard {
		rules = append(rules, map[string]any{
			"type":        "field",
			"inboundTag":  []string{XrayInboundTag},
			"ip":          egressGuardCIDRs,
			"outboundTag": xrayBlockOutboundTag,
		})
		if input.APIPort != 0 {
			rules = append(rules, map[string]any{
				"type":        "field",
				"inboundTag":  []string{XrayInboundTag},
				"port":        input.APIPort,
				"outboundTag": xrayBlockOutboundTag,
			})
		}
	}
	// Peer-to-peer file sharing is refused on every relay: BitTorrent by its
	// sniffed handshake on any port, and the ports and Xunlei domains above.
	rules = append(rules,
		map[string]any{
			"type":        "field",
			"inboundTag":  []string{XrayInboundTag},
			"protocol":    []string{"bittorrent"},
			"outboundTag": xrayBlockOutboundTag,
		},
		map[string]any{
			"type":        "field",
			"inboundTag":  []string{XrayInboundTag},
			"port":        p2pBlockPorts,
			"outboundTag": xrayBlockOutboundTag,
		},
		map[string]any{
			"type":        "field",
			"inboundTag":  []string{XrayInboundTag},
			"domain":      p2pBlockDomains,
			"outboundTag": xrayBlockOutboundTag,
		},
	)
	if input.APIPort != 0 {
		// The standard xray management layout: the "api" object registers the
		// gRPC service and implicitly creates an outbound handler tagged
		// "api"; a loopback dokodemo inbound accepts the client connections and
		// a routing rule steers exactly that inbound to it. HandlerService
		// carries rotation's user changes and the per-client outbounds;
		// RoutingService carries the per-client routing rules (see
		// XrayAPI.AddClientEgress). Per-user statistics stay off: they would be
		// a counter per retired credential that nothing reads.
		cfg["api"] = map[string]any{
			"tag":      "api",
			"services": []string{"HandlerService", "RoutingService"},
		}
		cfg["inbounds"] = append(cfg["inbounds"].([]any), map[string]any{
			"tag":      xrayAPIInboundTag,
			"listen":   "127.0.0.1",
			"port":     input.APIPort,
			"protocol": "dokodemo-door",
			"settings": map[string]any{
				"address": "127.0.0.1",
			},
		})
		rules = append(rules, map[string]any{
			"type":        "field",
			"inboundTag":  []string{xrayAPIInboundTag},
			"outboundTag": "api",
		})
	}
	if input.GatedLeases {
		// The only static route out for a client: the shared credentials.
		// Each lease's own rule is appended after this one at runtime, and
		// anything left over meets the blackhole default.
		rules = append(rules, map[string]any{
			"type":        "field",
			"inboundTag":  []string{XrayInboundTag},
			"user":        []string{"regexp:^" + credentialEmailPrefix},
			"outboundTag": xrayDirectOutboundTag,
		})
	}
	cfg["routing"] = map[string]any{
		"domainStrategy": "IPIfNonMatch",
		"rules":          rules,
	}

	return json.MarshalIndent(cfg, "", "  ")
}

func GenerateShortID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func GenerateUUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

func GenerateRealityKeyPair(xrayPath string) (RealityKeyPair, error) {
	if xrayPath == "" {
		xrayPath = "xray"
	}
	cmd := NewXrayCommand(context.Background(), xrayPath, "x25519")
	ConfigureBackgroundCommand(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return RealityKeyPair{}, fmt.Errorf("run %s x25519: %w: %s", xrayPath, err, strings.TrimSpace(string(out)))
	}
	return ParseRealityKeyPair(out)
}

// NewXrayCommand constructs an Xray subprocess without passing relay-owned
// environment variables to it. This shared boundary covers both one-shot key
// generation and the long-running relay process.
func NewXrayCommand(ctx context.Context, path string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = environmentForXray(os.Environ())
	return cmd
}

func environmentForXray(environ []string) []string {
	// Keep the ordinary process environment because Xray may need PATH, proxy or
	// certificate settings, and XRAY_* runtime configuration. Xray receives all
	// relay configuration through its config file and never needs OPENRUNG_*.
	// Filtering the whole application namespace is safer than maintaining a list
	// of today's secrets: future relay credentials are excluded by default too.
	filtered := make([]string, 0, len(environ))
	for _, entry := range environ {
		name, _, _ := strings.Cut(entry, "=")
		if !hasCaseInsensitivePrefix(name, openRungEnvironmentVariablePrefix) {
			filtered = append(filtered, entry)
		}
	}
	return filtered
}

func hasCaseInsensitivePrefix(value, prefix string) bool {
	return len(value) >= len(prefix) && strings.EqualFold(value[:len(prefix)], prefix)
}

func ParseRealityKeyPair(out []byte) (RealityKeyPair, error) {
	privateRe := regexp.MustCompile(`(?im)^\s*Private\s*Key:\s*([A-Za-z0-9_-]+)\s*$`)
	publicRe := regexp.MustCompile(`(?im)^\s*(?:Public\s*Key|Password\s*\(PublicKey\)):\s*([A-Za-z0-9_-]+)\s*$`)

	privateMatch := privateRe.FindSubmatch(out)
	publicMatch := publicRe.FindSubmatch(out)
	if privateMatch == nil || publicMatch == nil {
		return RealityKeyPair{}, fmt.Errorf("could not parse xray x25519 output: %s", strings.TrimSpace(string(out)))
	}

	return RealityKeyPair{
		PrivateKey: string(bytes.TrimSpace(privateMatch[1])),
		PublicKey:  string(bytes.TrimSpace(publicMatch[1])),
	}, nil
}
