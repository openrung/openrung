module github.com/openrung/openrung/sdkcore

go 1.26

require (
	github.com/openrung/openrung/brokerapi v0.13.0
	github.com/openrung/openrung/connectcore v0.18.1
	github.com/xtls/xray-core v1.260327.0
)

require (
	github.com/andybalholm/brotli v1.0.6 // indirect
	github.com/apernet/quic-go v0.59.1-0.20260217092621-db4786c77a22 // indirect
	github.com/cloudflare/circl v1.6.3 // indirect
	github.com/gorilla/websocket v1.5.3 // indirect
	github.com/hashicorp/yamux v0.1.2 // indirect
	github.com/juju/ratelimit v1.0.2 // indirect
	github.com/klauspost/compress v1.17.4 // indirect
	github.com/klauspost/cpuid/v2 v2.3.0 // indirect
	github.com/miekg/dns v1.1.72 // indirect
	github.com/openrung/openrung/punchcore v0.2.0 // indirect
	github.com/openrung/openrung/wsscore v0.8.0 // indirect
	github.com/pires/go-proxyproto v0.11.0 // indirect
	github.com/refraction-networking/utls v1.8.3-0.20260301010127-aa6edf4b11af // indirect
	github.com/xtls/reality v0.0.0-20260322125925-9234c772ba8f // indirect
	golang.org/x/crypto v0.49.0 // indirect
	golang.org/x/mod v0.33.0 // indirect
	golang.org/x/net v0.52.0 // indirect
	golang.org/x/sync v0.20.0 // indirect
	golang.org/x/sys v0.45.0 // indirect
	golang.org/x/text v0.35.0 // indirect
	golang.org/x/tools v0.42.0 // indirect
	google.golang.org/grpc v1.79.3 // indirect
	google.golang.org/protobuf v1.36.11 // indirect
	lukechampine.com/blake3 v1.4.1 // indirect
)

// In-repo builds compile the sibling modules from source, like every other
// consumer in this repository. A fetched sdkcore ignores these directives
// (replace applies only in the main module) and resolves the required
// versions above, so each require must equal the sibling's VERSION file.
replace github.com/openrung/openrung/brokerapi => ../brokerapi

replace github.com/openrung/openrung/connectcore => ../connectcore

replace github.com/openrung/openrung/punchcore => ../punchcore

replace github.com/openrung/openrung/wsscore => ../wsscore

// Xray-core is taken from a fork that carries one change on top of the
// required version: the core dial and listen path no longer imports
// github.com/sagernet/sing, so a build that links only the client outbound
// links no module under that path. This directive does not reach a module that
// requires sdkcore: the main module of every binary that links sdkcore must
// repeat it, and license-gate.sh fails a build that does not.
replace github.com/xtls/xray-core => github.com/openrung/xray-core v1.260327.0-openrung.1
