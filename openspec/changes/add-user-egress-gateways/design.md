## Context

Builds on `add-egress-gateway` (CONNECT tunnels, account proxies, `require_proxy`). There, gateways belong to the operator. Here they belong to users, who are not trusted by each other, and whose machines are not trusted by the VM.

```
 t10sub2 (VM)                                        user's machine, behind NAT
 account ─▶ proxy http://127.0.0.1:20007
                │ one loopback listener per gateway
                ▼
              hub ◀── control WebSocket ──────────── egress-gateway
                  ◀── data WebSocket (idle pool) ───      │
                  ◀── data WebSocket (one per provider connection) ──▶ provider:443
```

## Evidence

Emulated home link: 300 concurrent requests, 60 ms round trip, 200 KB prompts, 200 Mbps uplink, 20 s streams. Median extra wait before the first byte:

| Segment loss | 1 connection | 8 | 32 | one per request |
|---|---|---|---|---|
| 0.1% | 9.1 s, session died | 0.35 s | 0.35 s | 0.35 s |
| 1% | 7.1 s, session died | 3.8 s | 0.83 s | 0.83 s |

In-memory model (throughput cap per connection plus in-order stalls), single runs, no Caddy or TLS. It supports the shape of the decision, not exact numbers. Without loss one connection was enough.

Connection count does not create bandwidth: with 400 KB prompts a 20 Mbps uplink gave a 15–18 s median wait with one or eight connections.

### Measured with the implementation

Real TCP in Docker: gateway container, Caddy with TLS, `egress-loadtest`, netem on both sides (60 ms round trip). All streams start at once; events every 40 ms for 8 s. First event includes a new CONNECT and TLS handshake.

| Link | Prompt | Streams | OK | First event p50 / p99 | Longest stall p99 |
|---|---|---|---|---|---|
| 1% loss, no rate limit | 200 KB | 300 | 300 | 2.0 s / 3.4 s | 0.29 s |
| 1% loss, again with a warm pool | 200 KB | 300 | 300 | 1.2 s / 2.6 s | 0.20 s |
| 0.1% loss, 100 Mbps up | 200 KB | 300 | 300 | 3.9 s / 6.6 s | 0.31 s |
| 0.1% loss, 20 Mbps up | 50 KB | 150 | 150 | 3.1 s / 5.6 s | 0.45 s |
| 0.1% loss, 20 Mbps up | 50 KB | 300 | 276 | 5.6 s / 13.5 s | 0.96 s |
| 0.1% loss, 20 Mbps up | 200 KB | 300 | 176 | 12.9 s / 19.8 s | 3.0 s |

The failures are calls that got no data connection within 8 s on a saturated uplink. They are transient errors and do not bench accounts; D11 must keep a gateway below that point. The 100 Mbps and 20 Mbps / 200 KB rows were measured before the pool followed the load. Single runs.

A frozen gateway was marked down after 17 s; its streams resumed when it returned. A gateway reconnected within 2 s of a hub restart.

## Decisions

### D1: Dial-out WebSockets, not Tailscale, rathole or frp
Users' machines must not join the operator's private network, and the operator must not edit config per user. WebSockets over the existing HTTPS endpoint need neither.

### D2: One data connection per provider connection
Loss on one TCP connection stalls everything multiplexed on it, and caps its throughput. The gateway keeps idle data connections ready, so a new provider connection costs no extra round trip. No multiplexer is needed. HTTP/2 to a provider still shares one connection, exactly as it does directly.

The hub asks for connections with `need`; the gateway opens them. The gateway never sends on a data connection before the hub does, and the hub accepts no streams towards the VM.

### D3: A loopback listener per gateway
The hub exposes each gateway as an ordinary HTTP proxy on a fixed `127.0.0.1` port. Every client (HTTP, fingerprint, WebSocket, OAuth, plugins) works without change. A custom dialer was rejected: several clients build their own transport and would bypass it. Ports stay inside the t10sub2 process or container. A password per gateway keeps other local processes out, and the gateway checks it.

### D4: Authentication
Each device has an Ed25519 key that never leaves it. The hub sends a nonce; the device signs a fixed prefix, the hub's host name, the device ID and the nonce. The host name stops a rogue server relaying the signature. Data connections present a random ticket issued over the control connection. A new control connection replaces the old one.

Dial-out requires `https`, except to loopback for tests.

### D5: "Down" means the control connection is lost
With hundreds of connections, some always fail. The breaker in `internal/pkg/egress` would block a gateway after one failed CONNECT and bench each account tried for 30 s. For hub gateways, only loss of the control connection, for longer than a 5 s grace, counts as down. Then the listener closes and calls fail at once. Other failures are transient errors of one call.

Until the gateway's first answer byte arrives, the hub retries once on another data connection. Nothing has been sent to the provider by then: the only bytes written are the CONNECT request.

The OpenAI stream circuit skips hub gateways: independent stream cuts seconds apart are normal there.

A control loss does not cut running streams. Revocation does.

### D6: Limits
Per gateway: 8 idle data connections, growing with the load to 128, and 512 in total, with 32 dials at a time. Hub: 8192 data connections. A call waits up to 8 s for a connection. Reconnects use full-jitter backoff: up to 5 s for two minutes after losing a session, below the hub's 15 s startup grace, then up to 30 s.

### D7: The gateway protects its owner
The allowlist, port 443 and the public-address check run in the gateway, from its own configuration. The hub cannot widen them.

### D8: Ownership beside existing tables (phases 2 and 3)

| Table | Columns |
|---|---|
| `egress_gateways` | id, owner_user_id, name, device_id, public_key, proxy_id, port, capacity, capacity_limit, measured_mbps, last_seen_at, exit_ip, version, revoked_at |
| `egress_enrollments` | token_hash, owner_user_id, expires_at, used_at |
| `account_owners` | account_id (unique), user_id, gateway_id, disclosure_version, disclosed_at |
| `private_groups` | group_id, user_id, platform (unique per user and platform) |

Ports are never reused, so a proxy kept by the accounts of a revoked gateway cannot start to point at someone else's. Such a proxy stays, inactive, so that its accounts fail instead of going direct.

### D9: Users cannot choose an arbitrary route
User endpoints take a gateway ID they own, never a proxy address. They accept OAuth logins, and API keys with the provider's official base URL only, because a custom URL would make t10sub2 call hosts of the user's choice. Proxy records of gateways have no expiry and fallback `none`, and admin edits to them are refused.

### D10: Sign-in goes through the gateway
OAuth sessions are bound to the user and gateway. If the gateway is missing or offline, the exchange fails. About 25 places ignored a failed proxy lookup and went on without that proxy; they now fail. An account whose proxy was deleted gets one that never works. The server creates the account itself and returns no tokens.

### D11: Capacity uses existing account concurrency
The sum of `concurrency` over a gateway's accounts must not exceed its capacity. Capacity comes from an upload measurement (10 until then, at most 256) and can be lowered by the owner. A database trigger enforces it, because accounts change in many places: admin, import, bulk update, CRS sync. Only changes that add load are refused, so lowering a capacity never blocks other edits. A second trigger protects the route of a gateway's proxy.

Capacity is `uplink Mbps × 0.8 / 0.12`, where 0.12 Mbps is one stream with a 200 KB prompt every 20 s. Rough need:

    uplink Mbps ≈ requests/s × prompt MB × 8 + active streams × 0.04

### D12: Sharing
Private accounts are in an exclusive group only their owner may use. Three independent layers enforce it: database triggers (group membership, allowed users, keys, fallbacks), the scheduler's lists without a group leave owned accounts out, and the HTTP upstream refuses a call made for another user. Each is tested by removing it.
 Sharing is a separate decision with recorded consent, an owner-set concurrency and daily limit, and slots reserved for the owner. Withdrawal stops new shared requests at once.

The owner's consent is not the provider's permission. Only account types the operator has marked shareable can be shared. The list is configuration, API keys by default, so it can change later. OAuth and setup-token accounts stay private unless the operator adds them after checking the provider's terms.

### D13: Credentials at rest
Secret fields of `accounts.credentials` are encrypted one by one, in the database and in the scheduler's Redis cache. Encryption is deterministic (AES-256-GCM, nonce derived from the field and value), because SQL compares secrets: compare-and-swap updates, and accounts that share an API key. Equal secrets are therefore visible as equal.

It has its own key, `CREDENTIALS_ENCRYPTION_KEY`. The TOTP key was rejected: it is generated when missing, and would be lost with the process. Plain secrets are encrypted at startup in one transaction. t10sub2 refuses to start when stored secrets need a key it does not have. `-credentials decrypt` undoes it. The key is required for user accounts and optional otherwise.

## Threats

| Risk | Control |
|---|---|
| Operator reaches into the user's network | D7 |
| User reaches into the VM | Data connections start from the hub; early bytes close them |
| User uses another user's gateway | Owner checks (D9), per-gateway password, no published ports |
| Stolen enrolment token | Single use, 10 minutes, stored hashed |
| Stolen device | Revoke: connections close at once |
| Flooding the hub | D6, rate limit on failed handshakes |
| Operator misuses stored credentials | Cannot be prevented by design; disclosed when an account is added |

## Phases

1. **Tunnel**: hub and dial-out gateway, with devices listed in configuration. Trial on the operator's own machine, against a mock provider first.
2. **User gateways**: tables, enrolment, console page.
3. **User accounts**: ownership, OAuth fixes, encryption, private groups, sharing.
4. **Distribution**: signed binaries for macOS, Linux and Windows, service install, updates.

No one else is invited before phase 3 is done.

## Decisions by the operator (2026-11-25)

- Claude is the first platform.
- The encryption key is an environment variable, with a copy kept elsewhere.
- Sharing is limited to API keys by default; the list stays configurable.
- When a user leaves, stored credentials are deleted and usage history is kept.

## Open Questions

- Which API-key platforms may be marked shareable, after reading their terms?
- Is a bandwidth limit per gateway needed beyond capacity?
