# inbox-guard

ActivityPub inbox spam filter for Mastodon, Misskey, and any ActivityPub-compatible server.

Runs as a reverse proxy in front of `/inbox`. Filters messages before they reach your ActivityPub server.

## Features

- **Mention spam detection** — blocks posts with excessive `@mentions` (configurable threshold)
- **Targeted mention filtering** — optionally only enforce the mention filter when a post actually mentions your account or replies to one of your posts (avoids blocking unrelated group/broadcast mentions)
- **Content ratio check** — blocks posts with 2+ mentions where mentions dominate the content (no real content)
- **Keyword/URL block** — blocks posts containing specified keywords or URLs
- **Domain block** — blocks posts from specified domains
- **Silent drop (soft)** or **explicit reject (block)** modes
- **Zero dependencies** — standard library only, ~5MB Docker image (from scratch)
- **Health check** endpoint at `/health`
- **Prometheus-compatible metrics** at `/metrics` on a separate port (`METRICS_PORT`, default `9090`; not exposed on the public endpoint). Sender cancellations are reported separately as `inbox_guard_requests_canceled_total`, so they do not inflate the error counter.
- **Status page** on the metrics port: receive counts, per-activity-type breakdown, block reasons, top domains/actors, a 24-hour view, and a bounded in-memory summary of recent activities
- **Real-time log** over Server-Sent Events (`/events`) with automatic reconnect; the page falls back to a 15-second refresh without JavaScript
- **Responsive, DADS-based UI** using the Digital Agency Design System design tokens (vendored, MIT)

## Quick start

```yaml
# docker-compose.yml
services:
  inbox-guard:
    image: ghcr.io/ntsklab/inbox-guard:latest
    restart: always
    ports:
      - "3000:3000"
    environment:
      - BACKEND=http://your-ap-server:3000
      - ACTION=200
      - MAX_MENTIONS=5
      - BLOCK_KEYWORDS=bad-invite.example.com,spam-strings
      - BLOCK_DOMAINS=spam-server.example.com
    # NOTE: the image is built FROM scratch and contains no shell or wget,
    # so Docker cannot run an in-container healthcheck. Probe /health from
    # the orchestrator instead (e.g. a Kubernetes httpGet probe, or curl
    # from another container).
```

Then route `/inbox` traffic to inbox-guard.

## Environment variables

| Variable | Default | Description |
|---|---|---|
| `BACKEND` | **(required)** | Backend server URL to proxy to |
| `LISTEN_PORT` | `3000` | Port to listen on |
| `METRICS_PORT` | `9090` | Port for `/metrics` (separate from the public endpoint; must differ from `LISTEN_PORT`) |
| `TRUSTED_PROXIES` | loopback + RFC 1918/ULA | Comma-separated CIDRs or IPs of reverse proxies whose `X-Forwarded-For` is honored. Set to an empty value to trust no peer |
| `MAX_CONCURRENT_REQUESTS` | `16` | Maximum number of POST bodies processed at once; excess requests get `503` |
| `STATUS_ALLOWED_CIDRS` | loopback + private/CGNAT | Comma-separated CIDRs allowed to read the status page and `/metrics`. Set to an empty value to deny everyone |
| `STATUS_AGGREGATE_DNS` | (empty) | Headless service DNS name used to merge per-pod status stats, e.g. `inbox-guard-metrics.<namespace>.svc.cluster.local` |
| `ACTION` | `403` | HTTP status code to return when blocking (e.g. `403`, `200`) |
| `MAX_MENTIONS` | `4` | Maximum allowed @mentions in a post |
| `MAX_CONTENT_RATIO` | `0.9` | Max ratio of mention content to total content (0.0–1.0); requires 2+ mentions, `1.0` disables the check |
| `MAX_BODY_BYTES` | `1048576` | Max request body size in bytes (1 MiB). Larger requests are rejected with `413` |
| `MENTION_FILTER_TARGET` | `always` | When to enforce the mention filter. `always` (current behavior), `mentioned` (only if the post mentions your domain), `in_reply_to` (only if it replies to a post on your domain), or `mentioned_or_in_reply_to` |
| `LOCAL_DOMAIN` | (empty) | Your instance domain (e.g. `instance.example`). Required for `MENTION_FILTER_TARGET` other than `always`. If unset, the mention filter always runs |
| `BLOCK_KEYWORDS` | (empty) | Comma-separated keywords/URLs |
| `BLOCK_DOMAINS` | (empty) | Comma-separated domains to block |
| `LOG_LEVEL` | `info` | `info` or `debug` |
| `READ_TIMEOUT` | `10s` | Max duration for reading the entire request |
| `WRITE_TIMEOUT` | `30s` | Max duration before timing out writes |
| `IDLE_TIMEOUT` | `60s` | Max time to wait for next request on a keep-alive connection |
| `SHUTDOWN_TIMEOUT` | `30s` | Max time to wait for in-flight requests during graceful shutdown |

## Targeted mention filtering

By default (`MENTION_FILTER_TARGET=always`) the mention filter blocks any post whose mention
count or ratio exceeds the thresholds, regardless of who it is addressed to. On a busy
federated timeline this can reject posts that merely broadcast many mentions to remote users
but never mention anyone on your instance.

To only enforce the mention filter when a post is actually aimed at your instance, set:

```
MENTION_FILTER_TARGET=mentioned_or_in_reply_to
LOCAL_DOMAIN=instance.example
```

`LOCAL_DOMAIN` matching is used because ActivityPub implementations represent mentions
differently (Mastodon HTML `h-card`/`u-url mention`, Misskey `mention`, AP `tag` entries,
and plain-text `@user@domain`). The check covers all of them, plus the activity `to`/`cc`
recipient fields, which is the most reliable "this is addressed to us" signal across servers.

Modes:

| Mode | Mention filter applies when |
|---|---|
| `always` | always (default, legacy behavior) |
| `mentioned` | the post mentions a user on `LOCAL_DOMAIN` |
| `in_reply_to` | the post's `inReplyTo` points to a post on `LOCAL_DOMAIN` |
| `mentioned_or_in_reply_to` | either of the above |

If `MENTION_FILTER_TARGET` is not `always` but `LOCAL_DOMAIN` is unset, inbox-guard logs a
warning and falls back to `always` behavior.

## Security notes

- **Client address.** inbox-guard never trusts forwarding headers from an
  untrusted peer. `X-Forwarded-For` is rebuilt by walking the chain from right
  to left and taking the first address outside `TRUSTED_PROXIES`, so a sender
  cannot forge its own IP. The outer proxy must append
  (`$proxy_add_x_forwarded_for` in nginx, `option forwardfor` in HAProxy) or
  overwrite the header; a header left untouched by the proxy is discarded.
- `Forwarded`, `X-Real-IP`, `X-Original-URL` and `X-Rewrite-URL` are dropped or
  rewritten. `X-Forwarded-Proto` and `X-Forwarded-Host` are preserved only when
  the direct peer is trusted.
- **Encoded bodies.** POST requests with a `Content-Encoding` other than
  `identity` are rejected with `415`. The filters cannot inspect the body
  without changing the bytes the backend verifies against the HTTP Signature
  digest, so forwarding it would bypass filtering. ActivityPub peers send plain
  JSON.
- **Memory.** Bodies are capped at `MAX_BODY_BYTES` and at most
  `MAX_CONCURRENT_REQUESTS` are processed at once; excess requests get `503`
  with `Retry-After`. Size the container as
  `MAX_CONCURRENT_REQUESTS × MAX_BODY_BYTES × ~6` bytes of memory.
- The image runs as UID/GID 65534, with no shell and no writable filesystem.
- **Known limitation.** Activities whose `object` is only a URL
  (`"object": "https://..."`) and bodies that are not valid JSON contain no
  content to inspect and pass through. HTTP Signature and actor authenticity are
  verified by the backend, not by inbox-guard.

## Status page

The operator-facing status page is served on `METRICS_PORT` (default `9090`),
never on the public inbox port:

| Path | Content |
|---|---|
| `GET /` | HTML dashboard (auto-refreshes every 15s, no JavaScript needed) |
| `GET /status.json` | The same data as JSON |
| `GET /events` | Server-Sent Events stream of new activities, merged across all pods (15s heartbeat) |
| `GET /metrics` | Prometheus text format |

It shows totals, pass/block/error/cancel counts, the block rate, a per-activity-type
breakdown, block reasons, top source domains and actors, the last 24 hours, and
the most recent activities.

Access is limited to `STATUS_ALLOWED_CIDRS` (default: loopback plus private and
CGNAT ranges). The client address is taken from the trusted proxy chain, so a
sender-supplied `X-Forwarded-For` cannot be used to reach it. To publish it on a
LAN address only, add a LoadBalancer service and restrict its source range:

```yaml
apiVersion: v1
kind: Service
metadata:
  name: inbox-guard-status
  namespace: hollo-1
  annotations:
    # Cilium LB IPAM: pin an address from 192.168.80.0/24
    io.cilium/lb-ipam-ips: "192.168.80.20"
spec:
  type: LoadBalancer
  externalTrafficPolicy: Cluster
  # Optional extra restriction. Only set this if client source addresses are
  # always inside the listed ranges; otherwise keep the app-level
  # STATUS_ALLOWED_CIDRS as the control.
  # loadBalancerSourceRanges:
  #   - 192.168.100.0/24
  selector:
    app: inbox-guard
    role: spam-filter
  ports:
    - name: http
      port: 80
      targetPort: 9090
```

With JavaScript enabled the page connects to `/events` and prepends new
activities as they arrive, then refreshes the aggregated figures from
`/?fragment=1` every 15 seconds. Without JavaScript it falls back to the
15-second meta refresh.

The event stream is merged **server-side**: the pod that serves the connection
fans in its own feed and the local feed of every peer discovered through
`STATUS_AGGREGATE_DNS`, so each arrival appears once regardless of which replica
handled it. Without `STATUS_AGGREGATE_DNS` it streams only the local pod. The
header shows the number of pods in the stream. Use `/events?scope=local` to
follow a single pod.

The layout is responsive: below 560px the live log becomes labelled, stacked
rows and the cards collapse to two columns.

The UI uses the [Digital Agency Design System (DADS) v2.18.3](https://design.digital.go.jp/dads/)
design tokens. `dads.css` is vendored verbatim (MIT, see `LICENSE-DADS`);
`status.css` is the local layout layer built on those tokens.

The recent-activity table is kept in memory only (last 100 events) and is
bounded: timestamp, type, actor domain, mention count, body size, block reason,
and the first 160 characters of the plain-text content. Full bodies are never
stored, and nothing is written to disk. The `top actors`/`top domains` maps are
capped at 1000 distinct keys, so a flood of unique actors cannot grow memory.

With more than one replica, set `STATUS_AGGREGATE_DNS` to the DNS name of a
headless service that selects the pods and exposes the metrics port. Each
request then merges the local snapshots of all pods (the page shows how many
answered). Add the pod network to `STATUS_ALLOWED_CIDRS`; the default includes
`10.0.0.0/8`. Use `/status.json?scope=local` to inspect a single pod.

```yaml
apiVersion: v1
kind: Service
metadata:
  name: inbox-guard-metrics
spec:
  clusterIP: None
  selector:
    app: inbox-guard
  ports:
    - name: metrics
      port: 9090
      targetPort: 9090
```

## Adding custom filters

1. Create a new file in `filters/` implementing the `Filter` interface:

```go
package filters

type MyFilter struct { /* config */ }

func (f *MyFilter) Check(content, actor string, r *http.Request) string {
    // Return "" if allowed, "reason string" if blocked
    return ""
}
```

2. Register it in `filter.go` → `buildFilterChain()`.

## Deployment

inbox-guard sits behind a reverse proxy and filters ActivityPub inbox requests before they reach your server.

ActivityPub has two types of inbox endpoints:

| Type | Path examples | Description |
|---|---|---|
| **Shared inbox** | `/inbox` | Server-wide endpoint. Most deliveries, including spam, arrive here. |
| **Personal inbox** | `/users/alice/inbox` (Mastodon), `/@alice/inbox` (Misskey) | Per-user endpoint. Used for replies, DMs, and single-recipient deliveries. |

**Both** must be routed through inbox-guard. If personal inboxes bypass it, a spammer can evade the filter by targeting individual users.

All POST requests are inspected regardless of path; other methods are proxied directly.

### nginx

```nginx
# Route all inbox traffic through inbox-guard
location /inbox {
    proxy_pass http://inbox-guard:3000;
    proxy_set_header Host $host;
    proxy_set_header X-Forwarded-For $remote_addr;
    proxy_set_header X-Forwarded-Proto $scheme;
}

# Mastodon-style personal inboxes
location /users/ {
    # still route /users/*/inbox through inbox-guard
    location ~ /users/[^/]+/inbox$ {
        proxy_pass http://inbox-guard:3000;
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-For $remote_addr;
        proxy_set_header X-Forwarded-Proto $scheme;
    }
    proxy_pass http://your-ap-server:3000;
    proxy_set_header Host $host;
    proxy_set_header X-Forwarded-For $remote_addr;
    proxy_set_header X-Forwarded-Proto $scheme;
}
```

### HAProxy

See [`haproxy.cfg.sample`](haproxy.cfg.sample) for a complete configuration. Key routing rules:

```haproxy
# Shared inbox — exact match
acl is_inbox path /inbox

# Personal inbox — any path ending with /inbox
# (catches /users/alice/inbox, /@bob/inbox, etc.)
acl is_personal_inbox path_end /inbox

use_backend inbox_guard if is_inbox
use_backend inbox_guard if is_personal_inbox
default_backend ap_server
```

## Architecture

```
external AP server
       │
       ▼
   reverse proxy (nginx / HAProxy)
       │
       ├── /*/inbox ─────────► inbox-guard ─► your AP server
       └── /* ───────────────► your AP server
```
