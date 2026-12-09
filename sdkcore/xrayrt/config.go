// SPDX-License-Identifier: MPL-2.0

package xrayrt

import (
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"

	"github.com/openrung/openrung/brokerapi"
	"github.com/openrung/openrung/connectcore"

	"github.com/xtls/xray-core/app/dispatcher"
	"github.com/xtls/xray-core/app/proxyman"
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/protocol"
	"github.com/xtls/xray-core/common/serial"
	"github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/proxy/vless"
	vlessout "github.com/xtls/xray-core/proxy/vless/outbound"
	"github.com/xtls/xray-core/transport/internet"
	"github.com/xtls/xray-core/transport/internet/reality"

	// The features and transports the one outbound needs. Nothing else is
	// linked: no inbound proxy, no other protocol, no JSON config loader.
	_ "github.com/xtls/xray-core/app/proxyman/outbound"
	_ "github.com/xtls/xray-core/transport/internet/tcp"
	_ "github.com/xtls/xray-core/transport/internet/tls"
)

const (
	outboundTag = "relay"
	// The uTLS fingerprint the sing-box outbound of the other hosts uses
	// (connectcore/client.BuildSingBoxConfig), so a relay sees the same
	// handshake from every kind of client.
	utlsFingerprint = "chrome"
	// REALITY short IDs are at most eight bytes; a shorter one is padded with
	// zero bytes, as both tunnel cores do when they read it from a config file.
	shortIDBytes     = 8
	realityKeyBytes  = 32
	spiderParameters = 10
)

var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// buildConfig turns a candidate into an Xray configuration with one outbound
// (VLESS over TCP with REALITY and the Vision flow) and no inbound. The
// outbound connects to the spec's bridge when one is in use; the credential
// and the REALITY parameters are the relay's either way.
//
// Errors never quote a field's value: the credential and the key are secrets,
// and the error reaches the engine's log.
func buildConfig(spec connectcore.TunnelSpec) (*core.Config, error) {
	relay := spec.Relay
	if relay.Protocol != brokerapi.ProtocolVLESSRealityVision {
		return nil, errors.New("relay protocol is not vless-reality-vision")
	}
	if relay.Flow != brokerapi.FlowVision {
		return nil, errors.New("relay flow is not xtls-rprx-vision")
	}
	host, port := spec.OutboundAddress()
	if host == "" || port <= 0 || port > 65535 {
		return nil, errors.New("relay has no usable address")
	}
	if !uuidPattern.MatchString(relay.ClientID) {
		return nil, errors.New("relay credential is not a UUID")
	}
	if relay.ServerName == "" {
		return nil, errors.New("relay has no REALITY server name")
	}
	publicKey, err := base64.RawURLEncoding.DecodeString(relay.RealityPublicKey)
	if err != nil || len(publicKey) != realityKeyBytes {
		return nil, errors.New("relay REALITY public key is not a 32-byte base64url value")
	}
	if len(relay.ShortID) > 2*shortIDBytes {
		return nil, errors.New("relay REALITY short ID is longer than 8 bytes")
	}
	shortID := make([]byte, shortIDBytes)
	if _, err := hex.Decode(shortID, []byte(relay.ShortID)); err != nil {
		return nil, errors.New("relay REALITY short ID is not hexadecimal")
	}

	security := &reality.Config{
		Fingerprint: utlsFingerprint,
		ServerName:  relay.ServerName,
		PublicKey:   publicKey,
		ShortId:     shortID,
		SpiderX:     "/",
		// The client reads ten values from this slice when a handshake turns
		// out not to be with the relay, without checking its length. Xray's
		// JSON loader always allocates it; a configuration built as protobuf
		// has to do the same, or that path indexes an empty slice.
		SpiderY: make([]int64, spiderParameters),
	}
	return &core.Config{
		App: []*serial.TypedMessage{
			serial.ToTypedMessage(&dispatcher.Config{}),
			serial.ToTypedMessage(&proxyman.OutboundConfig{}),
		},
		Outbound: []*core.OutboundHandlerConfig{{
			Tag: outboundTag,
			SenderSettings: serial.ToTypedMessage(&proxyman.SenderConfig{
				StreamSettings: &internet.StreamConfig{
					ProtocolName:     "tcp",
					SecurityType:     serial.GetMessageType(security),
					SecuritySettings: []*serial.TypedMessage{serial.ToTypedMessage(security)},
				},
			}),
			ProxySettings: serial.ToTypedMessage(&vlessout.Config{
				Vnext: &protocol.ServerEndpoint{
					Address: xnet.NewIPOrDomain(xnet.ParseAddress(host)),
					Port:    uint32(port),
					User: &protocol.User{
						Account: serial.ToTypedMessage(&vless.Account{
							Id:         relay.ClientID,
							Flow:       relay.Flow,
							Encryption: "none",
						}),
					},
				},
			}),
		}},
	}, nil
}

// destination parses a dial address into an Xray TCP destination. A hostname
// stays a hostname, so the relay resolves it.
func destination(network, address string) (xnet.Destination, error) {
	switch network {
	case "tcp", "tcp4", "tcp6":
	default:
		return xnet.Destination{}, fmt.Errorf("xrayrt: network %q is not supported, only tcp", network)
	}
	host, portText, err := xnet.SplitHostPort(address)
	if err != nil {
		return xnet.Destination{}, errors.New("xrayrt: dial address is not host:port")
	}
	if host == "" {
		return xnet.Destination{}, errors.New("xrayrt: dial address has no host")
	}
	port, err := xnet.PortFromString(portText)
	if err != nil || port == 0 {
		return xnet.Destination{}, errors.New("xrayrt: dial address has no usable port")
	}
	return xnet.TCPDestination(xnet.ParseAddress(host), port), nil
}
