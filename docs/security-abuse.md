# Security And Abuse Notes

## Volunteer Exposure

Direct-exit relays are simple, but they put relay operators in the
destination-visible path. Destination services, abuse desks, and network
operators may see the relay's public IP as the source. For a volunteer-run
relay, that is typically the volunteer's own residential or server IP.

## Broker Controls

The [API](api.md) and the [broker deployment guide](../deploy/broker/README.md)
document these:

- A relay can prove a lasting identity with an Ed25519 key. By default, one
  source address can register only a limited number of new relay identities a
  day.
- By default, the broker dials a direct relay's advertised address before it
  lists the relay, and again while the relay stays registered.
- Relay lists are signed, and clients verify the signature.
- The endpoints that apps and relays use are rate limited.
- An enrolled client can get its own short-lived credential for a relay.
  Disabling a client revokes its credentials.
- Relay state can be kept in PostgreSQL.

The broker should avoid storing:

- Browsing destinations.
- Client traffic metadata.
- Full client IP logs unless operationally required.

The [privacy policy](https://openrung.org/privacy/) says which connection
records OpenRung keeps today, and for how long.

## Relay Controls

[Architecture](architecture.md) and the
[relay deployment guide](../deploy/relay/README.md) describe what the relay
image does:

- It refuses connections to loopback and private addresses, and refuses
  BitTorrent and Xunlei traffic that it recognizes.
- In direct mode, it changes its shared credential every hour.
- It ships a limit on how many new destination addresses a server can contact
  per second.
- It writes no line per client connection unless the operator turns on one of
  its [connection logs](../deploy/relay/README.md#connection-logs).

## Dedicated Exit Mode

Dedicated exit mode is planned, and should become the preferred public mode:

```text
Censored client -> volunteer-run entry relay -> dedicated exit server -> public website/app
```

This reduces volunteer exposure and enables centralized abuse handling at the dedicated exit layer.
