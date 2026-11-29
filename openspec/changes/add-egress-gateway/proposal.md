## Why

t10sub2 calls providers directly from the machine it runs on. The only ways to change that are per account: an account proxy, or `custom_base_url`, which works for Anthropic OAuth/setup-token accounts only and puts proxy credentials in the request URL. We want the last hop of every provider call to go through remote gateways, each serving specific accounts, without giving that gateway access to tokens or prompts.

## What Changes

- New `gateway.egress.proxy_url` and `gateway.egress.bypass_hosts` settings (`GATEWAY_EGRESS_PROXY_URL`, `GATEWAY_EGRESS_BYPASS_HOSTS`). Off by default.
- When set, provider calls with no account proxy go through the gateway: HTTP, streaming, OpenAI WebSocket, OAuth and token refresh, usage and quota checks, batch image jobs.
- No direct fallback. If the gateway is down, the call fails, and the failure does not bench the account.
- New `gateway.egress.require_proxy`: refuse calls from accounts with no proxy instead of sending them direct.
- Accounts are pinned to gateways with the existing account proxy. Dead tunnels fail within 15 s, are skipped for 5 s, and bench only their own accounts, for 30 s.
- Batch image calls now use the account's proxy. This is a behaviour change even with egress routing off, as is the 15 s CONNECT limit for HTTP proxies.
- New `egress-gateway` program: an authenticated CONNECT tunnel limited to an allowlist of hosts on port 443.

## Capabilities

### New Capabilities
- `egress-gateway`: default egress routing in t10sub2, and the remote tunnel gateway.

## Impact

- **Backend**: new `internal/pkg/egress`, new `cmd/egress-gateway`, small edits where provider clients are built.
- **Database, admin API, frontend**: none.
- **Operations**: new hosts to run and monitor. Each is on the path of every call of its accounts. boxhop gets an `egress-gateway` app and private (loopback-only) relay ports.
