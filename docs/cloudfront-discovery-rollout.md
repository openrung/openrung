# CloudFront-first discovery

The shared discovery attempt order is:

1. CloudFront (`https://d3f4s4oto38tve.cloudfront.net/`) without SNI, retaining
   exact distribution hostname verification.
2. Azure (`https://cdn-edge-cxdnhsg2aadmaubj.z02.azurefd.net/`) with normal SNI
   and exact endpoint hostname verification.
3. Cloudflare (`https://broker.openrung.org/`) with existing opportunistic ECH.
4. Azure again without SNI, authenticating the shared Azure edge certificate
   and relying on the signed relay list for broker identity.

The first three retain the 2.5-second stagger and race: a later successful
peer can cancel pending requests. The fourth is a separate phase, started only
after every endpoint-bound attempt fails. Every non-loopback relay list still
requires signature verification. Azure's two modes use separate connection
pools, preventing a stronger request from reusing a weaker connection.

CloudFront first avoids sending Azure SNI when CloudFront succeeds before the
next stagger tick. Slow or failed CloudFront attempts still permit Azure SNI;
ordinary DNS can also expose endpoint names. This reduces hostname exposure
without promising that discovery hides every hostname.

`DefaultBrokerURL` remains the stable Cloudflare URL. An exact built-in URL
persisted as the primary (including Azure) uses the shared default ordering.
Whitespace is trimmed; other URL spelling differences, including a missing
trailing slash, remain genuine overrides. Custom overrides run alone before
defaults. The engine retains the configured primary for recovery, separately
from the verified winner used for session requests, so a fallback cannot erase
an override on reconnect. Desktop, Android, and iOS use the same engine fetcher;
directory reads delegate to the same brokerapi policy.

All hosts, including desktop and CLI, retarget session telemetry to each
verified discovery winner. This also drains queued events to the new front
after recovery; in-flight uploads keep their captured endpoint and TLS mode.
Since connectcore 0.23.0 the winner is the fallback: uploads try the dedicated
telemetry front first (see [architecture](architecture.md)).
Normal-SNI Azure winners retain hostname verification for telemetry, including persistent outbox
flushes and heartbeats; recovery to no-SNI explicitly clears the old mode. Before any successful discovery, telemetry retains its configured/bootstrap destination.

## Changing a front

Changing a front's address changes `brokerapi` and the broker-front contract
vectors, so follow [versioning](versioning.md) and the
[contract vectors](../connectcore/contract/README.md). Merging the `VERSION`
changes publishes the module tags. `openrung-mobile-app` picks the change up
when it moves its module pins and re-vendors the vectors.

## Operational notes

Front selection rationale, reachability evidence, and the open origin/client-IP
work are tracked in the private operations notes, not here.
