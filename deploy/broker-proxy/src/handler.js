// Core request-handling logic for the broker proxy Worker, factored out of src/index.js so it
// can be unit-tested under Node with injected fetch/cache fakes (see test/handler.test.mjs).
//
// Behavior:
//   - GET /api/v1/relays (exact path): proxied to the origin with a 10 s timeout. A 200 response
//     is returned to the client unchanged AND a complete copy (body + ALL headers) is stored in
//     this colo's Cache API for 900 s. If the origin times out, errors at the network layer, or
//     returns >= 500, the stored copy is served with `X-OpenRung-Stale: 1` instead of the
//     failure. Non-200 2xx (a 206 partial body would poison the fallback), 3xx, and 4xx
//     responses (404, 429 back-pressure) are semantic answers and pass through unmasked, never
//     stored. A network error with a cold cache returns a JSON 502 (previously the exception
//     bubbled up as an opaque Cloudflare error page).
//   - GET /api/v1/app-manifest: the apps' signed update manifest. It is fetched from the
//     release that carries it, never from the broker origin, and kept in this colo's Cache API
//     for 300 s. The apps verify its signature and refuse an older copy than the one they hold,
//     so this front can only delay a new manifest. An app that checks while the colo still holds
//     the previous one counts the check as done and waits for its next one, so the delay for
//     that app is up to its check interval, not 300 s.
//   - Everything else: byte-for-byte passthrough with fetch-layer caching disabled and NO
//     timeout (the speed-test endpoint deliberately holds the connection open).

// Keep the ticket-bearing control-plane leg encrypted all the way to the
// broker origin. Port 8080 remains available only as an explicit development
// override; it must never be the production default.
export const DEFAULT_ORIGIN = "https://broker-origin.openrung.org";

// Shared secret proving to the origin's Caddy that a request came from this Worker; only then does
// Caddy pass the Worker's X-Forwarded-For through to the broker. Set via `wrangler secret put
// ORIGIN_AUTH`; see deploy/broker/README.md.
export const ORIGIN_AUTH_HEADER = "X-OpenRung-Origin-Auth";

const RELAYS_PATH = "/api/v1/relays";
const WSS_TICKETS_PATH = "/api/v1/wss/tickets";
const ORIGIN_TIMEOUT_MS = 10_000;
const WSS_TICKET_TIMEOUT_MS = 10_000;

// The apps' update manifest: a signed envelope the apps ask their broker fronts for before they
// try its release URL themselves. The source is that release URL; overridable via the
// APP_MANIFEST_SOURCE var (tests, wrangler dev). The apps read at most 1 MiB and give a front
// 10 s, so the fetch here gives up sooner.
const APP_MANIFEST_PATH = "/api/v1/app-manifest";
export const DEFAULT_APP_MANIFEST_SOURCE =
  "https://github.com/openrung/openrung-mobile-app/releases/latest/download/update-manifest.json";
export const APP_MANIFEST_MAX_BYTES = 1024 * 1024;
export const APP_MANIFEST_TTL_SECONDS = 300;
const APP_MANIFEST_TIMEOUT_MS = 8_000;

// How long a stale copy may be served after the last healthy 200. Every client validates relay
// `expires_at` against the `server_time` carried in the SAME response body, so client-side
// expiry checks are self-consistent and CANNOT bound edge staleness either way — the bound has
// to live at the edge. The relay-list signing spec fixes the stale window at 15 minutes inside
// a 30-minute signed `not_after`, so the edge cap is 900 s to match. Exported so the tests can
// couple the header value and the TTL bound to this one constant.
export const STALE_TTL_SECONDS = 900;

// Version namespace for stored fallback copies, appended to the cache-key URL as
// `__or_cache_v`. Bump to 2 when the signing broker deploys, so pre-signing headerless bodies
// can never replay to signature-requiring clients.
const CACHE_KEY_VERSION = "1";

// Never let Cloudflare's fetch layer cache origin responses. The Cache API copy above is the
// only cache, and it is only ever READ on origin failure — the freshness path always hits the
// origin.
const NO_FETCH_CACHE = { cacheTtl: 0, cacheEverything: false };

// Factory so tests can inject a fake fetch and cache. `fetchImpl(request, init)` must behave
// like global fetch; `cache` must expose the Cache API's put/match.
export function createHandler({ fetchImpl, cache }) {
  return async function handle(request, env, ctx) {
    const originBase = env && env.ORIGIN ? env.ORIGIN : DEFAULT_ORIGIN;
    const url = new URL(request.url);

    // Never proxied: the broker origin holds no manifest, and this path must not load it.
    if (url.pathname === APP_MANIFEST_PATH) {
      return appManifest(request, url, env, ctx, fetchImpl, cache);
    }

    const proxied = buildProxiedRequest(request, url, originBase, env && env.ORIGIN_AUTH);

    if (request.method === "GET" && url.pathname === RELAYS_PATH) {
      return relaysWithStaleFallback(proxied, request.url, ctx, fetchImpl, cache);
    }

    if (request.method === "POST" && url.pathname === WSS_TICKETS_PATH) {
      return wssTicketPassthrough(proxied, fetchImpl);
    }

    // All other paths/methods: passthrough exactly as before. No timeout — the speed-test
    // endpoint is long-lived by design.
    return fetchImpl(proxied, { cf: NO_FETCH_CACHE });
  };
}

async function appManifest(request, url, env, ctx, fetchImpl, cache) {
  if (request.method !== "GET") {
    const refused = sourcedError(405, "method not allowed");
    refused.headers.set("Allow", "GET");
    return refused;
  }

  const cacheKey = new Request(`${url.origin}${APP_MANIFEST_PATH}`, { method: "GET" });
  const cached = await cache.match(cacheKey);
  if (cached) {
    return cached;
  }

  const source = env && env.APP_MANIFEST_SOURCE ? env.APP_MANIFEST_SOURCE : DEFAULT_APP_MANIFEST_SOURCE;
  let manifest;
  try {
    const upstream = await fetchImpl(new Request(source), {
      cf: NO_FETCH_CACHE,
      redirect: "follow",
      signal: AbortSignal.timeout(APP_MANIFEST_TIMEOUT_MS),
    });
    if (upstream.status !== 200) {
      await upstream.body?.cancel();
      return upstream.status === 404
        ? sourcedError(404, "no manifest")
        : sourcedError(502, "manifest source failed");
    }
    manifest = await readAtMost(upstream, APP_MANIFEST_MAX_BYTES);
  } catch {
    return sourcedError(502, "manifest source unreachable");
  }
  // The signature is the apps' to check. This only keeps something that is plainly not a
  // manifest envelope, an error page for instance, from being stored and served for 300 s.
  if (manifest === null || !isManifestEnvelope(manifest)) {
    return sourcedError(502, "manifest source returned something else");
  }

  // The bytes as fetched: nothing is parsed out and written again.
  const response = new Response(manifest, {
    status: 200,
    headers: {
      "Content-Type": "application/json",
      "Content-Length": String(manifest.byteLength),
      "Cache-Control": `public, max-age=${APP_MANIFEST_TTL_SECONDS}`,
      "X-Content-Type-Options": "nosniff",
    },
  });
  ctx.waitUntil(cache.put(cacheKey, response.clone()));
  return response;
}

function isManifestEnvelope(bytes) {
  try {
    const envelope = JSON.parse(new TextDecoder("utf-8", { fatal: true }).decode(bytes));
    return (
      envelope !== null &&
      typeof envelope === "object" &&
      envelope.schema === 1 &&
      typeof envelope.payload_b64 === "string"
    );
  } catch {
    return false;
  }
}

// An answer this Worker gives itself on a path it serves from a release. Never stored.
function sourcedError(status, message) {
  return new Response(JSON.stringify({ error: message }), {
    status,
    headers: { "Content-Type": "application/json", "Cache-Control": "no-store" },
  });
}

// The whole body, or null once it is longer than `limit`. The declared length is only a hint.
async function readAtMost(response, limit) {
  if (Number(response.headers.get("Content-Length")) > limit) {
    await response.body?.cancel();
    return null;
  }
  const chunks = [];
  let length = 0;
  const reader = response.body.getReader();
  for (;;) {
    const { done, value } = await reader.read();
    if (done) {
      break;
    }
    length += value.byteLength;
    if (length > limit) {
      await reader.cancel();
      return null;
    }
    chunks.push(value);
  }
  const bytes = new Uint8Array(length);
  let offset = 0;
  for (const chunk of chunks) {
    bytes.set(chunk, offset);
    offset += chunk.byteLength;
  }
  return bytes;
}

async function wssTicketPassthrough(proxied, fetchImpl) {
  try {
    const response = await fetchImpl(proxied, {
      cf: NO_FETCH_CACHE,
      redirect: "manual",
      signal: AbortSignal.timeout(WSS_TICKET_TIMEOUT_MS),
    });
    // Tickets and ticket errors are per-client state. Preserve the streaming
    // body and all semantic headers (notably Retry-After), but prohibit every
    // downstream/shared cache from storing them.
    const uncached = new Response(response.body, response);
    uncached.headers.set("Cache-Control", "no-store");
    uncached.headers.set("Pragma", "no-cache");
    return uncached;
  } catch {
    return new Response(JSON.stringify({ error: "broker ticket origin unreachable" }), {
      status: 502,
      headers: { "Content-Type": "application/json", "Cache-Control": "no-store" },
    });
  }
}

function buildProxiedRequest(request, url, originBase, originAuth) {
  const origin = new URL(originBase);
  const target = new URL(url);

  // Preserve path + query; swap scheme/host/port to the origin.
  target.protocol = origin.protocol;
  target.hostname = origin.hostname;
  target.port = origin.port;

  const proxied = new Request(target, request);

  // Surface the real client IP to the origin. The origin's Caddy passes X-Forwarded-For through
  // to the broker only for requests carrying ORIGIN_AUTH_HEADER, so a client-supplied value is
  // always dropped and the credential is attached only alongside Cloudflare's own client IP.
  // Without one, the request goes unauthenticated and the origin keys it on its immediate peer.
  proxied.headers.delete("X-Forwarded-For");
  proxied.headers.delete(ORIGIN_AUTH_HEADER);
  const clientIp = request.headers.get("CF-Connecting-IP");
  if (clientIp) {
    proxied.headers.set("X-Forwarded-For", clientIp);
    if (originAuth) {
      proxied.headers.set(ORIGIN_AUTH_HEADER, originAuth);
    }
  }
  proxied.headers.set("X-Forwarded-Proto", "https");

  return proxied;
}

async function relaysWithStaleFallback(proxied, requestUrl, ctx, fetchImpl, cache) {
  // Cache key: a bare GET on the full client URL (query string included — `limit` etc. vary the
  // response body) plus the version-namespace param (see CACHE_KEY_VERSION: bump to 2 when the
  // signing broker deploys, so pre-signing headerless bodies can never replay to
  // signature-requiring clients).
  const keyUrl = new URL(requestUrl);
  keyUrl.searchParams.set("__or_cache_v", CACHE_KEY_VERSION);
  const cacheKey = new Request(keyUrl, { method: "GET" });

  let originResponse = null;
  try {
    originResponse = await fetchImpl(proxied, {
      cf: NO_FETCH_CACHE,
      signal: AbortSignal.timeout(ORIGIN_TIMEOUT_MS),
    });
  } catch {
    // Network error or 10 s timeout — fall through to the stale path below.
  }

  if (originResponse !== null && originResponse.status === 200) {
    // Healthy: hand the origin response to the client unchanged and stash a complete copy for
    // later. Only a full 200 may be stored — a 206 partial body would poison the fallback with
    // a truncated relay list.
    ctx.waitUntil(storeFallbackCopy(cache, cacheKey, originResponse.clone()));
    return originResponse;
  }

  if (originResponse !== null && originResponse.status < 500) {
    // Non-200 2xx (204, 206) and 3xx/4xx are semantic answers (404, 429 back-pressure): pass
    // them through unchanged, never store them, never mask them with stale data.
    return originResponse;
  }

  // Origin failed (network error, timeout, or 5xx): serve the last healthy list if this colo
  // still holds one.
  const cached = await cache.match(cacheKey);
  if (cached) {
    if (originResponse !== null) {
      // Discard the unconsumed 5xx body we are about to drop on the floor; leaving the stream
      // unread leaks it in workerd ("response body not consumed").
      ctx.waitUntil(Promise.resolve(originResponse.body?.cancel()).catch(() => {}));
    }
    // Serve the stored copy with ALL of its headers intact — body + X-OpenRung-Relays-Signature
    // must survive byte-for-byte (see storeFallbackCopy) — re-marked so nothing downstream
    // re-caches or rewrites it, and so clients/telemetry can detect the degraded serve.
    const stale = new Response(cached.body, cached);
    stale.headers.set("Cache-Control", "no-store, no-transform");
    stale.headers.set("X-OpenRung-Stale", "1");
    return stale;
  }

  if (originResponse !== null) {
    // 5xx with a cold cache: nothing better to offer — pass the origin error through.
    return originResponse;
  }

  // Network error with a cold cache: return a real JSON 502 instead of letting the exception
  // surface as an opaque Cloudflare error page.
  return new Response(JSON.stringify({ error: "broker origin unreachable" }), {
    status: 502,
    headers: {
      "Content-Type": "application/json",
      "Cache-Control": "no-store",
    },
  });
}

// Store a fallback copy of a healthy 200, preserving ALL origin headers — not just
// Content-Type: the broker will soon send X-OpenRung-Relays-Signature computed over the exact
// body bytes, and a stale-served response must keep body + signature intact or
// signature-requiring clients will reject it. Two edits only: the origin's `no-store` is
// replaced with the hard stale cap (the Cache API refuses to store a no-store response; the
// stored copy is only ever read on origin failure), and Set-Cookie is dropped so no per-client
// cookie can be replayed to other clients.
async function storeFallbackCopy(cache, cacheKey, copy) {
  const buf = await copy.arrayBuffer();
  const cached = new Response(buf, copy);
  cached.headers.set("Cache-Control", `public, max-age=${STALE_TTL_SECONDS}`);
  cached.headers.delete("Set-Cookie");
  await cache.put(cacheKey, cached);
}
