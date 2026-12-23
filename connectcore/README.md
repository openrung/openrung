# connectcore

`github.com/openrung/openrung/connectcore` is OpenRung's UI-agnostic client
policy engine, promoted to a nested Go module (ADR-001 D3) so clients outside
this repository — the mobile apps foremost — can pin and consume the same
implementation the desktop app and terminal client run.

The module root is the connection engine: the connect state machine, candidate
ladder and client-side ranking, address-family fallback (a relay an access
answer names by IPv6 is dialled at its public IPv4 endpoint when IPv6 is
unavailable or does not answer, see `family.go`), relay-local WSS front fallback, the punch
attempt policy, per-user relay access with failover across the broker's fronts
inside one time budget (`access.go`), mid-session health monitoring and
failover, the directory cache, and the internet/readiness probes. Its subpackages carry the rest of
the client policy layer:

- `client` — the sing-box config builder (TUN and proxy inbounds, mobile's
  DoH-failover DNS shape, fake-IP DNS so the relay resolves destination
  hostnames, split tunneling), the sing-box process runner, relay
  selection and usability, and the thin broker-client adapters.
- `clienttelemetry` — the closed failure-reason classifier and the telemetry
  event model, outbox, and session manager shared with the mobile apps.
- `discovery` — staggered multi-front relay-directory fetching over
  `brokerapi`, decoded into the exported relay schema.
- `proxyconfig` — the stable local proxy endpoint policy and the opt-in shell
  integration.
- `contract` — the embedded cross-repo contract vectors (failure
  classification, relay decoding, broker fronts, event sequences, access
  outcome tokens) and their Go loaders; the mobile repository vendors the JSON
  files under `contract/vectors/`.

Everything platform-specific reaches the engine through narrow interfaces
(`interfaces.go`): event sink, persistence, OS proxy control, elevation, the
installation key that per-user relay access (`access.go`, ADR-006) signs with,
and the NAT punch transport (`PunchEstablisher` — implemented in the root module's
`internal/enginepunch` over the quic-go transport in `internal/punch`, which
deliberately stays out of this module). Hosts report their application version
either at link time (`-X …/connectcore/client.appVersion=…`, used by the
in-repo builds) or in code via `client.SetAppVersion` — the route for fetched
consumers such as mobile bindings, which cannot inject a dependency's private
symbol and would otherwise report the `dev` default in telemetry.

## Tunnel runtimes

The engine starts a tunnel core only through `Engine.TunnelRuntime`
(`tunnelruntime.go`). It hands the runtime each connect-ladder candidate and
decides the candidate with its own readiness check and end-to-end probe. There
are two ways to be a runtime:

- **sing-box config** (`TunnelRuntime.Run`). The engine builds a sing-box
  config for the candidate and the runtime executes it; the default, used by
  the desktop app and the terminal client, runs sing-box as a child process.
  In proxy mode the engine reserves a stable loopback proxy port, waits for
  the core to bind it, and probes and monitors the tunnel through it.
- **core-neutral spec** (`SpecRuntime.RunSpec`, in `tunnelspec.go`). A
  runtime that also implements `SpecRuntime` runs a core other than sing-box.
  It is handed a `TunnelSpec` — the relay descriptor with its credential, and
  the loopback bridge address when the candidate goes through a WSS front or
  a punched path — and builds its own configuration; no sing-box config is
  built. Each run it returns implements `TunnelDialer`, and the engine uses
  that dialer instead of a port: a run is ready once it has started, and the
  start-up probe and the health sweeps send their requests through it.
  Nothing listens for the tunnel, the engine resolves and reserves no proxy
  port, and it leaves the OS proxy alone. The host carries traffic with
  `Engine.DialTunnel`, which dials through the promoted run and returns
  `ErrTunnelNotConnected` while none is.

A dial through a core can succeed before the relay has been contacted, so a
`TunnelDialer` connection proves nothing by itself; the probe through it,
under the probe's own deadlines, is what decides a candidate. A failed probe
is staged like the loopback one, so WSS fallback and the ladder behave the
same with either kind of runtime.

A host that carries its own connections sees a relay stop answering before
the health sweeps, `HealthProbeInterval` apart, add up to a verdict. It
reports that with `Engine.SuspectTunnel`: the engine sweeps at once and then
`SuspectProbeInterval` apart until a sweep passes or `HealthFailureThreshold`
is reached. The threshold and the network-alive gate decide as they always
do, so the report alone never retires a relay, and a local outage puts the
sweeps back on the regular interval.

A `SpecRuntime` is proxy mode only: a connect in TUN mode fails at the
`tunnel_runtime` stage before anything is dialed, and split-tunnel rules do
not reach it. Mobile hosts keep their own runtime through `MobileHost`.

A host that embeds the engine in another application identifies itself with
`PlatformSDKAndroid` or `PlatformSDKIOS` in `Engine.Platform`. Like
`PlatformCLI`, these send no platform header and label the engine's telemetry
through the `platform` attribute, so such a session is not counted as an
OpenRung app.

## Telemetry identity and the off switch

The engine reports a closed set of connection outcomes to the broker
(`clienttelemetry`), under a client ID that is the same for every session of
an installation. Where the ID comes from depends on the host:

- A mobile host supplies it (`MobileHost.InstallID`).
- Every other host has it in a file named `client-id`, created on first use.
  By default the file is under `os.UserConfigDir()/openrung`. A host that
  sets `Engine.ClientIDDirectory` has it in that directory instead: the choice
  for a host whose process has no user configuration directory, or that runs
  inside another application and keeps its files in a directory of its own.
  When the file can be kept in neither place, each process reports a new ID.

Events wait in a queue until the broker has accepted them. By default the
queue is in memory and ends with the process. A host that sets
`Engine.TelemetryOutboxDirectory` has it in a file there instead
(`clienttelemetry.Outbox`): the engine creates the directory when a session
first records an event, and what a session could not upload is uploaded by a
later one. One engine at a time owns the file, through a lock it takes with
its first session and releases in `Stop`; an engine that finds the file owned
keeps its events in memory. So a host that builds a new engine on the same
directory calls `Stop` on the old one first, and a host whose process ends
without `Stop` loses nothing, because the lock ends with the process. A
mobile host opens the outbox itself and lends it (`MobileHost.Outbox`); the
engine never closes that one.

Uploads go to the dedicated telemetry front (`brokerapi.TelemetryFrontURL`)
first, and to the front discovery chose when that fails; the engine then leaves
the dedicated front out for 30 minutes (`clienttelemetry.DedicatedFront`).
Only the discovery front's refusal makes the outbox discard a batch. A host's
outbox send function takes part without any change: it is called with the URL,
and the Azure TLS mode in the context, of each front in turn, and reports a
refusal as `clienttelemetry.ErrBatchRejected`. With a custom broker every
upload goes to that broker.

`Engine.TelemetryDisabled` turns telemetry off. No telemetry session is begun,
so no event is recorded, queued or uploaded and no heartbeat is sent; the
outbox in `TelemetryOutboxDirectory` is not opened and its directory is not
created; the public-address lookup
that labels events with a location is not made; a connect reads or creates no
client ID; and discovery and WSS ticket requests carry no client or session
identifier. Connecting, failover and per-user access work as they do with
telemetry on.

## Diagnostics

The engine also keeps a bounded in-memory diagnostic log (`diagnostics.go`)
for a host's "send diagnostics" action: a per-front timeline of each broker
request it makes for discovery, per-user access and WSS tickets (DNS, TCP
connect, TLS, request written, first response byte, body read, error), and
the engine's own log lines covering relay attempts, transport fallback and
failover. Tunnel-core output is not recorded. `Engine.Diagnostics` returns
it structured; `DiagnosticsJSON` and `DiagnosticsText` return strings for
bindings. Every export redacts relay credentials, access/lease/ticket tokens,
UUIDs, and IP addresses other than relay, relay-hub and broker-front
endpoints. Nothing is persisted or uploaded by the engine.

## Dependencies and versioning

Relay wire types come from `brokerapi`'s exported relay schema, and
the WSS transport mechanics from `wsscore`; both are sibling nested modules
this module pins by version for external consumers, while in-repo builds use
local `replace` directives.

Versioning follows the repository's nested-module convention: bump `VERSION`
in the same PR as any change (CI enforces it), and the tag workflow publishes
`connectcore/vX.Y.Z` on merge. Because external consumers resolve the sibling
modules through this module's `go.mod` requirements rather than the local
replaces, a change that relies on new `brokerapi`/`wsscore`/`punchcore` API
must bump that sibling's VERSION and this module's `require` line together.
See `docs/architecture.md` for the pin/upgrade procedure.

## License

MPL-2.0 (see `LICENSE` in this directory). Copyright OpenRung Foundation.
The rest of the repository is GPL-3.0-or-later.
