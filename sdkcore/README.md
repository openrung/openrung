# sdkcore

`github.com/openrung/openrung/sdkcore` is the Go core of the OpenRung SDK:
what an application embeds so that it keeps reaching its own backends when the
direct path to them is refused. It is in-app and proxy-only. There is no VPN,
nothing changes for the rest of the device, and TLS stays end to end between
the application and its backend, so certificate pinning keeps working and a
relay sees the destination host and ciphertext.

This module is the engine side. The bindings and wrappers applications
actually call (Kotlin, Swift) are built on top of it in their own repository.

## How it works

The SDK owns a loopback proxy. The application points its HTTP client at it
and declares which hosts are its own backends.

- A connection to a host that was **not declared** always goes direct. It is
  never carried through a relay, in any mode.
- A connection to a **declared** host goes direct first. If the direct path
  fails, the host is remembered as needing a relay until the network changes,
  and later connections to it go through an OpenRung relay.
- A connection to **port 80** always goes direct, to a declared host as to
  any other, in every mode. Plain HTTP is something a relay could read and
  alter, and a relay is meant to see a destination and ciphertext. Such a
  connection is not watched, and its failure says nothing about the host.
- The relay path is the shared connection engine (`connectcore`) with
  Xray-core running inside the process (`xrayrt`). Nothing listens for the
  tunnel. The proxy reaches it through `Engine.DialTunnel`, so no other
  process on the device can use it.

## Surface

```go
sdk, err := sdkcore.New()          // binds the proxy; it carries direct traffic from here on
endpoint := sdk.Proxy()            // 127.0.0.1, port, username, password

err = sdk.Start(sdkcore.Config{
    Hosts:    []string{"api.example.org", "*.cdn.example.org"},
    Mode:     sdkcore.ModeAuto,    // or ModeAlways, ModeOff
    Key:      installationKey,     // connectcore.InstallationKey, from private storage
    StateDir: privateDir,              // client ID, unsent telemetry, user ID
    OnState:  func(state sdkcore.State) { /* idle, direct, connecting, relayed, failed */ },
})

sdk.ReportFailure("api.example.org")   // a failure only the application can see
sdk.UpdateNetworkState(networkState)   // from the platform's connectivity callbacks
sdk.Stop()
```

- **Hosts** are exact names or `*.suffix`, which matches every name below the
  suffix but not the suffix itself. IP addresses, ports, schemes and patterns
  for a whole top-level domain are refused.
- **Modes.** `auto` is the behaviour above. `always` sends every connection to
  a declared host, other than one to port 80, through a relay and never falls
  back to the direct path. `off` sends everything direct and contacts neither
  a broker nor a relay.
- **States.** `idle` (not started), `direct` (no relay connection open or
  wanted), `connecting`, `relayed`, `failed` (no relay could be reached;
  direct traffic is unaffected).
- **`ReportFailure`.** TLS is end to end, so a certificate that does not
  belong to the host, or a handshake that never completes, is visible only to
  the application. Reporting it treats a declared host like one whose direct
  connection failed. The SDK never retries anything itself.
- **`UpdateNetworkState`.** A change of network clears the memory of which
  declared hosts needed a relay, so the direct path is tried again.
- **`StateDir`.** A private directory for what the SDK keeps between runs:
  its telemetry client ID, telemetry not yet uploaded and the broker-assigned
  user ID. The SDK looks nowhere else, so it needs no home or user
  configuration directory, which an application's process may not have.

## Telemetry

The connection engine reports the outcome of its relay connections to the
broker: a closed set of events (a connect was attempted, succeeded or failed
and why, a relay was replaced, the connection ended, and a heartbeat while it
is up) with timings. Each is labelled with the SDK version, the platform,
and the device's public address with its country, city and network operator,
which the engine looks up once per connect. No event names a declared host
or a destination of the application's traffic.

Events carry a **client ID**: a random identifier kept in
`StateDir/client-id`, so an installation is one client however often the
application starts. With no `StateDir` the engine falls back to the user
configuration directory, and where there is none (an application process on
Android) every process is a new client.

Events the broker has not yet accepted are kept in `StateDir/telemetry`, a
directory the SDK creates when it first has an event to keep. They are
uploaded by a later session: after `Stop` and `Start` in the same process, or
after the application has been started again. With no `StateDir` they are
held in memory and end with the session. If two processes use one `StateDir`
at the same time, the first owns the file and the other keeps its events in
memory.

`Config.DisableTelemetry` turns all of it off. Nothing is recorded, queued or
sent, `StateDir/telemetry` is not created, the address lookup is not made, no client ID is created, and the SDK's
broker requests carry no client or session identifier. Relaying works the
same. Telemetry is **on by default**: the outcomes are what shows whether
relaying works for an application's users, and telling those users what is
collected is the application's part, so the switch is the application's too.

## The proxy

One listener on `127.0.0.1`, on a random port, speaking **HTTP CONNECT** and
**SOCKS5** (username and password authentication, `CONNECT` only). Both
require the credentials generated for this process, and nothing is dialed
before a client has presented them.

The proxy is bound by `New` and lives for the whole process. It carries
direct traffic before `Start`, after `Stop`, and while no relay can be
reached: a failed SDK must not break the application's networking.

The port and the credentials do not change while the process lives, because
an application's clients keep them. A system may take a listening socket
away from a process it has suspended, and the socket does not listen again
when the process runs again. The proxy therefore binds the same port again
whenever its socket has stopped listening: at once when accepting fails for
a reason other than a passing shortage, and otherwise within a few seconds,
when it finds that its own port refuses a connection. A connection the
application opens in that interval fails; connections already open are not
affected.

Two things follow from "the proxy opens connections and nothing more":

- Hand it **hostnames**. A declared host is recognised by its name; a
  connection to an address the application resolved itself is an undeclared
  one. HTTP CONNECT always carries the name; with SOCKS5, use the form that
  leaves resolution to the proxy (`socks5h`).
- An `http://` URL sent through an HTTP proxy is a request in absolute form,
  not a `CONNECT`, and is answered `405`. SOCKS5 on the same port takes
  plain HTTP, and so does a `CONNECT` to the backend's plain-HTTP port. On
  either side a connection to port 80 goes direct and is never relayed. Plain
  HTTP on another port is routed like any other connection, so a relay that
  carries it sees it unencrypted: use TLS for what a relay should not read.

## When a failing connection moves to the relay

"No answer came back" does not prove that the backend received nothing, so
the proxy never sends application data twice. A declared host's direct
connection, on any port but 80, is watched until the backend has sent its
first byte, and it counts as failed if the dial fails, the connection is
reset or closed, or nothing arrives within a deadline of the application's
first byte. What happens to that one connection then depends on what it has
already sent:

| The application has sent on the direct path | The connection |
| --- | --- |
| Nothing | continues through the relay |
| Exactly one complete TLS ClientHello with no early data, and nothing after it | has the ClientHello sent again through the relay; the application sees one slow connection |
| Anything else: plain HTTP (on a port other than 80), another protocol, early data, a ClientHello the parser does not fully account for, any byte after the ClientHello | is closed with an error; later connections use the relay |

Once any byte from the backend has reached the application, the connection is
never moved: the application is inside an exchange no other connection can
continue. A reset in the opening seconds of such a connection still marks the
host, so the next connection uses the relay; a reset later in a connection's
life is treated as ordinary and marks nothing. Neither does anything that
follows the application ending its own side of a connection, unless the
backend then stays silent until the deadline. A connection dialed before a
network change marks nothing when it fails after it: it failed with its
network, which says nothing about the host on the new one.

A connection to port 80 is outside all of this. It is never moved and never
marks its host, and it goes direct even when the host's other connections use
the relay.

The ClientHello parser (`clienthello.go`) is strict, and a doubt is a
refusal. To keep the replayable case available, the proxy forwards nothing
beyond a complete ClientHello on the direct path until the backend has
answered.

Retrying a failed request is the application's decision. Nothing here
retries one.

## Relay connection lifetime

In `auto` the engine connects when a declared host first needs a relay; in
`always` it connects at `Start`. It disconnects after 10 minutes with no
relayed connection open, and connects again on the next need. After a failed
connect it is not asked again for 30 seconds, or until the network changes.

A dial through the tunnel returns before the relay has been contacted (see
`connectcore.TunnelDialer`), so the proxy bounds the relay path itself: how
long a connection waits for the engine to have a relay, and how long it waits
for the first byte through one.

The engine learns that a relay has stopped answering from its periodic health
check: three failed sweeps, 30 seconds apart. Until then the proxy would keep
handing connections to that relay, so the proxy reports what its connections
see. A connection through the relay counts against it when it fails before a
byte comes back: the relay reports an error or resets it, or nothing arrives
within the first-byte deadline. A connection that the application gave up on
does not count, and neither does one the destination ended in an orderly way.
A byte back on any connection through the relay clears the count.

Two such failures to different destinations, or three in all, make the proxy
call `Engine.SuspectTunnel`. One destination that is down looks the same from
the proxy as a relay that is, which is why one destination needs more. The
report is not a verdict. The engine runs a health sweep at once and, while
sweeps fail, the next ones at least 2 seconds apart; three failures with the local
network alive move it to another relay, as on the regular interval. A sweep
that passes ends the matter, and a local network that looks down leaves the
relay in place. The proxy reports at most once in 30 seconds for one relay, so
a burst of failing connections is one report. A change of relay or of network
starts the count again.

## Packages

- `sdkcore` — the SDK surface, the proxy, the routing policy and the relay
  connection's lifetime.
- `sdkcore/xrayrt` — the `connectcore.SpecRuntime`: builds an Xray
  configuration from a `TunnelSpec` (one VLESS outbound over TCP with REALITY
  and the Vision flow, no inbound), runs one instance per candidate, and
  exposes each run as a dialer. It replaces Xray's default log handler, which
  would otherwise print every destination to standard output, and turns the
  core's per-connection failure into an error the shared failure classifier
  understands.
- `sdkcore/cmd/sdkclient` — a headless host with the wiring a binding uses
  (declared hosts, mode, broker, a file-backed installation key, a state
  directory, `-no-telemetry`), for the network lab and for debugging:

  ```bash
  go run ./cmd/sdkclient -hosts 'api.example.org' -state-dir ./state
  ```

  It prints the proxy URL, with this process's credentials, and then the
  state changes and the engine's log. It has no platform to tell it about
  the network, so it looks at the machine's default route at start and again
  on `SIGHUP`, and reports what it sees through `UpdateNetworkState`.

## What it links, and why that is checked

Applications under other licenses embed this module, so its build must not
contain GPL-licensed code. Two things keep it that way.

**The Xray-core fork.** Released Xray-core imports `github.com/sagernet/sing`
(GPL-3.0-or-later) from its core dial path. `go.mod` therefore replaces
Xray-core with a tag of [openrung/xray-core](https://github.com/openrung/xray-core)
that is the same release plus one commit removing those imports. A `replace`
directive applies only in the main module of a build: **every module that
links `sdkcore` into a binary must repeat that line**, or it links the
released Xray-core and the GPL module with it.

**The license gate.** `license-gate.sh` lists the modules a package links,
for every platform the SDK ships on, and fails if one is under
`github.com/sagernet/` or is missing from `linked-modules.txt`, the reviewed
list with each module's license. A new dependency is a deliberate edit to
that list, made together with `THIRD_PARTY_NOTICES.md` (section 9). CI runs
it on `cmd/sdkclient`; another module that links `sdkcore` runs it on its own
package:

```bash
sh license-gate.sh                                    # this module's headless host
sh license-gate.sh /path/to/module ./package extra-modules.txt
```

## Limits

- TCP only. No UDP, so no HTTP/3 through the proxy.
- A connection through a relay cannot be half-closed. When the application
  finishes sending, the rest of the response has 30 seconds.
- Split-tunnel rules, TUN mode and NAT punching do not apply: the engine runs
  in proxy mode with a core-neutral runtime.

## Validation

```bash
go vet ./...
go test -race ./...
sh license-gate.sh
```

The tests run the real proxy on loopback with both ways out replaced: the
direct path by a dialer that maps hostnames to in-process backends, the relay
path by a fake engine. Every backend records what it received, which is how
the replay rules are checked. Nothing leaves the process. End-to-end
behaviour against a real broker and relays is covered by the network lab
(`test/e2e`, `make e2e` from the repository root), which runs the headless
host on a simulated internet.

## Versioning

The module follows the repository's nested-module convention
([versioning](../docs/versioning.md)): every change other than a
`README.md`-only edit advances `VERSION`, and merging it tags
`sdkcore/vX.Y.Z`. Its `go.mod` requires the released sibling modules at the
versions in their `VERSION` files; CI checks that, because in-repository
builds use local `replace` directives and would not notice a stale one.

## License

MPL-2.0 (see `LICENSE` in this directory). Copyright OpenRung Foundation.
The rest of the repository is GPL-3.0-or-later.
