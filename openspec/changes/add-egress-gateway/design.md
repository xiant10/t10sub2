## Context

Motivation is in proposal.md. What matters for the design:

- Almost all model calls pass through `httpUpstreamService.Do` / `DoWithTLS`. They already accept a proxy URL, taken from the account's proxy.
- OpenAI WebSocket calls dial separately (`coderOpenAIWSClientDialer.Dial`).
- OAuth, token refresh, usage, quota and batch image calls each build their own client. There are about 15 places.
- Proxying is already done with CONNECT for https targets, so TLS is end to end.

```
 client ──▶ t10sub2 ══ CONNECT + Basic auth ══▶ egress-gateway ──▶ provider:443
              └───────────── provider TLS, end to end ──────────────┘
```

### Target deployment

t10sub2 runs on a cloud VM. Each Mac mini serves specific accounts and connects out through its own rathole service, so each account keeps one fixed exit IP.

```
 cloud VM                                             Mac minis (behind NAT)
 t10sub2 ─ account A ─▶ 127.0.0.1:18081 ═ rathole ═▶ egress-gateway (mini1) ──▶ provider
         └ account B ─▶ 127.0.0.1:18082 ═ rathole ═▶ egress-gateway (mini2) ──▶ provider
```

Each gateway is an ordinary HTTP proxy in t10sub2, and the account's proxy setting is the mapping. `require_proxy` closes the gap for an account that has none. The default gateway (`proxy_url`) stays available for a single shared gateway.

## Goals / Non-Goals

**Goals**
- Pin accounts to gateways with the existing account proxy. One optional default covers the rest.
- One gateway's outage must not slow or bench accounts pinned to another.
- The gateway cannot read or change requests.
- Never go direct silently.
- A gateway outage must not damage account state.
- With egress routing off, only two things change: the CONNECT limit (D9) and batch images (D10).

**Non-Goals**
- Inspecting, logging or rewriting requests at the gateway.
- Routing rules per platform or group.
- Load balancing, or moving an account to another gateway when its own is down. That would change its IP.
- Admin UI. This is deployment configuration.
- Changing TLS fingerprint code (see Limits).

## Decisions

### D1: Tunnel, not a remote executor
The gateway forwards encrypted bytes. An executor that receives the whole request could log and route, but it would hold every token and prompt, and would have to reproduce HTTP/2, SSE, WebSocket, timeouts and error mapping. The tunnel reuses proxy code that already handles these.

### D2: Choose the route where each client is built
`egress.ProxyForURL(explicit, target)` is used where the target is known (HTTP upstream, WebSocket). `egress.Resolve(explicit)` is used for clients that only call fixed provider endpoints. The order is: account proxy, bypass, gateway, direct.

- Rejected: giving accounts a synthetic proxy at load time. It would leak into admin edits, scheduling and stored proxy IDs.
- Rejected: `HTTPS_PROXY`. Go's default transport honours it, but most clients here build their own transport and would ignore it. It would also capture unrelated traffic.
- Rejected: defaulting inside `proxyurl.Parse`. It is shared with payments, captcha, pricing and proxy probes.

Cost: a new client that skips these helpers goes direct. Review has to catch it.

### D3: Process-wide setting, applied at startup
`egress.Configure` runs before any client is built, because some clients are cached for the life of the process. Changing the gateway needs a restart. Invalid settings stop startup.

### D4: Refuse plain-text targets
A forward proxy receives `http://` requests unencrypted, credentials included. Such targets return `ErrPlaintextTarget` unless their host is bypassed. Loopback and private literal IPs always bypass, so local upstreams keep working. Named local hosts, such as `host.docker.internal`, must be listed.

### D5: Gateway failures are not account failures
Today "connection refused" or a 407 benches an account for 10 minutes. With a shared gateway, one restart would bench every account tried. Transport errors on gateway-routed HTTP calls are wrapped in `egress.GatewayError`, and the classifier treats these as non-persistent. The request still fails over and is recorded. Account-proxy failures keep the old behaviour.

The account-proxy case is D9.

### D6: Gateway security
| Risk | Control |
|---|---|
| Open proxy | Basic auth, constant-time compare, password of at least 24 characters |
| Password on the wire | TLS required; plaintext needs `EGRESS_ALLOW_PLAINTEXT=true`, for private networks |
| Reaching other hosts | Required host allowlist, no bare `*`, port 443 only |
| SSRF, DNS rebinding | Non-public addresses refused at connect time, after DNS |
| Resource exhaustion | Header limits, 4096 tunnels, shared 15-minute idle timeout |
| Data in logs | Host, duration and byte counts only |

The idle timer covers both directions together, because a model can be silent on one side for minutes. It must stay above `response_header_timeout`.

The gateway adds no headers, so the provider sees only the gateway's IP address.

### D7: Small, separate program
`cmd/egress-gateway` uses the standard library only and builds into its own image. A general proxy (Squid, Caddy forwardproxy) also works, since t10sub2 only needs CONNECT with Basic auth. Ours makes the allowlist and private-address checks mandatory.

### D8: Refuse instead of going direct
With accounts pinned to gateways there is usually no default one, and an account whose proxy was removed would go out from the VM. With `require_proxy`, such calls fail with `ErrProxyRequired`. Clients that only take a proxy URL get an unresolvable `.invalid` address. Bypassed and local targets still work.

### D9: Dead tunnels
rathole's server accepts connections while the far end is dead, so a dial succeeds and nothing answers. Go waits 60 s for CONNECT; the fingerprint dialer waited without a limit of its own. Now:

- **CONNECT is limited to 15 s** for every HTTP proxy, in the HTTP, fingerprint, WebSocket and shared (`httpclient`) clients. It must exceed the gateway's 10 s dial timeout. The deadline is on the connection and is cleared by the first response byte. The fingerprint dialer also gets dial and TLS handshake limits and honours cancellation.
- **A failed tunnel is skipped for 5 s**, then one call probes it. Others fail at once. State is per proxy address. Established connections are not affected.
- **An account pinned to a dead tunnel is unscheduled for 30 s**, not 10 minutes, so failover picks accounts on other gateways and it returns soon after the tunnel does.

The last two apply only to our own tunnels: the default gateway, or an HTTP proxy on a loopback or private address, a `.internal` name or a bare name, and only while egress routing is configured. Bought proxies keep the 10-minute rule. A wrong password (407) also keeps it, because waiting does not help.

The client cancelling never counts as a tunnel failure.

### D10: Batch images follow the account
Gemini and Vertex batch image calls used a shared client that ignored the account's proxy. They now use it. This applies whether or not egress routing is configured.

### D11: Same call, different address
A call through a gateway must reach the provider as the same call t10sub2 would make directly: same TLS offer, HTTP version, headers and body. Only the source address and the TCP connection differ. Three rules apply to our own tunnels (as defined in D9):

- **HTTP/2 stays HTTP/2.** The existing fallback to HTTP/1.1 after HTTP/2 errors through a proxy is skipped, because a tunnel cannot cause them.
- **The tunnel is never named upstream.** Accounts with a custom base URL append their proxy, password included, to the request URL; tunnels are left out.
- **Use `http://`** inside rathole or a private network. TLS fingerprint profiles do not apply behind `https://` (see Limits).

`cmd/egress-gateway/fidelity_test.go` compares both routes at the provider for every HTTP mode, and a service test does so for WebSocket. Not covered: TCP-level traits and timing, which belong to the connection the gateway makes.

## Coverage

| Path | Through gateway |
|---|---|
| Model calls, HTTP and SSE | Yes |
| OpenAI WebSocket | Yes |
| OAuth, token refresh, privacy settings | Yes |
| Usage, quota and reset credits | Yes |
| Vertex token exchange, Gemini/Vertex batch image | Yes |
| OpenAI OAuth plugin | Gateway URL is passed; the plugin must honour it |
| Content moderation, prompt audit, web search, channel monitor | No |
| Download of generated images from provider CDNs | No |
| CRS sync, captcha, payments, login providers, pricing, updates, S3 | No |

Uncovered rows go out as before. If the goal is that no provider-related traffic leaves the t10sub2 host directly, enforce it with that host's firewall.

## Limits

- **TLS fingerprint profiles:** existing code uses a standard TLS client when the proxy scheme is `https`. Accounts with a profile therefore lose it behind an `https://` gateway. With an `http://` gateway on a private network, the profile still applies.
- **No failover between gateways:** accounts pinned to a gateway stop when it does. Restarting it cuts streams that outlive `EGRESS_DRAIN_TIMEOUT` (60 s).
- **Latency:** one extra hop per new connection. Pooled connections reuse the tunnel.
- **First call after an outage:** one call per 15–20 s waits the full 15 s while a silent tunnel is probed.
- **OpenAI stream circuit:** existing code quarantines a proxy for 10 minutes after two stream cuts within a minute. An unstable tunnel can trip it. Tune `gateway.openai_proxy_stream_circuit`.
- **Proxy fallback:** an expired proxy with fallback `direct` or `proxy` moves its accounts. For pinned accounts leave the expiry empty and fallback `none`.
- **Ops attribution:** calls without an account proxy show `unknown` instead of `direct`, because the gateway has no proxy ID.
- **Existing sessions:** accounts will be seen from a new IP address once this is on.

## Rollout

1. Deploy one gateway and check it with curl (deploy/egress-gateway/README.md).
2. Add it as a proxy on one test account and watch streaming.
3. Add the other gateways and assign every account.
4. Set `GATEWAY_EGRESS_REQUIRE_PROXY=true` and restart t10sub2.
5. Roll back by unsetting it and clearing the account proxies. There is no data to migrate.

## Open Questions

- Should content moderation and image downloads be covered? Image CDNs would widen the allowlist.
