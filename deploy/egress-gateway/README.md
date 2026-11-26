# Egress gateway

Sends sub2api's provider calls through a remote tunnel. TLS stays end to end, so the gateway never sees tokens or prompts. Design and limits: `openspec/changes/add-egress-gateway/design.md`.

Choose a setup:

- **Several Mac minis behind rathole, each serving specific accounts:** section A.
- **One gateway for every account, on a host with an address:** section B.
- **Gateways that dial out to sub2api, without rathole or open ports:** section C (trial).

# A. Mac minis behind rathole

sub2api runs on the relay VM. Every Mac has its own gateway, password and relay port. Examples use `~/projects/boxhop`.

## A1. Publish the image (once per release)

```bash
docker buildx build --platform linux/arm64 -f deploy/egress-gateway/Dockerfile \
  -t ghcr.io/xiant10/sub2api-egress-gateway:latest --push .
```

The Macs must be able to pull it.

## A2. Add one gateway per Mac

```bash
./deploy/bin/boxhop-deploy instance add gw-mini1 --app egress-gateway --node mini1   # prints the relay port
./deploy/bin/boxhop-deploy relay sync <relay>
./deploy/bin/boxhop-deploy node sync mini1 <ssh-host>
ssh <ssh-host> 'cd boxhop-deploy && ./bin/boxhop-deploy node up gw-mini1'
```

Private instances have no domain, and the relay opens them on `PRIVATE_BIND_ADDR` only. Use `127.0.0.1` if sub2api runs directly on the VM. If it runs in Docker, use the bridge address, usually `172.17.0.1`, and keep those ports closed in the VM's firewall for anything but Docker.

Macs must not sleep: `sudo pmset -a sleep 0`. Colima starts at login, so enable automatic login.

## A3. Check from where sub2api runs

```bash
curl -s http://HOST:18081/healthz      # end to end: an open port alone proves nothing
curl -s -x http://sub2api:PASSWORD@HOST:18081 'https://api64.ipify.org?format=json'   # this Mac's IP
```

`HOST` is `127.0.0.1`, or `host.docker.internal` inside the sub2api container. The password is `EGRESS_PASSWORD` in `instances/gw-mini1/.env`.

## A4. Map accounts

1. In sub2api admin, add an HTTP proxy per Mac: that host and port, user `sub2api`, its password. Leave the expiry empty and fallback `none`.
2. **Test** it and check that the IP is that Mac's.
3. Assign it to the accounts of that Mac. When adding an account by login, choose the proxy before logging in.
4. When every account has one, set `GATEWAY_EGRESS_REQUIRE_PROXY=true` and restart. Accounts without a proxy are then refused instead of going out from the VM. Local upstreams by name go in `GATEWAY_EGRESS_BYPASS_HOSTS`.

While a Mac is down, its accounts are skipped for 30 seconds at a time and nothing else is affected. They are never moved to another Mac.

# B. One shared gateway

## B1. Run the gateway on the remote host

```bash
cd deploy/egress-gateway
cp .env.example .env
openssl rand -hex 24     # put this in EGRESS_PASSWORD
docker compose up -d --build
```

Pick one link type:

| | Private network (WireGuard, Tailscale) | Public, with TLS |
|---|---|---|
| `EGRESS_BIND` | the private IP | `0.0.0.0`, firewalled to sub2api's IP |
| TLS | leave `EGRESS_TLS_*` empty, set `EGRESS_ALLOW_PLAINTEXT=true` | put `tls.crt` and `tls.key` in `certs/`, readable by uid 1000 |
| sub2api URL | `http://sub2api:PASSWORD@10.0.0.2:8443` | `https://sub2api:PASSWORD@gw.example.com:8443` |
| TLS fingerprint profiles | still apply | do not apply |

The certificate must be trusted by the sub2api host. Restart the gateway after renewing it. If the password is not hex, URL-encode it in the sub2api URL.

`EGRESS_ALLOWED_HOSTS` must list every provider host you use. `*.x` matches subdomains of `x`, not `x` itself.

## B2. Check it from the sub2api host

```bash
curl -s -o /dev/null -w 'tunnel=%{http_connect} http=%{http_code}\n' \
  -x "$GATEWAY_EGRESS_PROXY_URL" https://api.anthropic.com/v1/models
```

Expect `tunnel=200 http=401` (no API key was sent). `tunnel=407` means a wrong password, `403` a host not in the allowlist, and `502` that the gateway could not reach the provider.

## B3. Turn it on

Set these for sub2api and restart it:

```bash
GATEWAY_EGRESS_PROXY_URL=https://sub2api:PASSWORD@gw.example.com:8443
GATEWAY_EGRESS_BYPASS_HOSTS=host.docker.internal,*.internal.example   # optional
```

The startup log prints the gateway address without the password. An account's own proxy still takes precedence. To turn it off, clear the variable and restart.

# C. Dial-out gateways

The gateway connects to sub2api's own HTTPS address. It needs no inbound port, domain or rathole. Design: `openspec/changes/add-user-egress-gateways/design.md`.

## C0. Self-service

Set `GATEWAY_EGRESS_HUB_ENABLED=true` and `GATEWAY_EGRESS_REQUIRE_PROXY=true`, restart sub2api once, and publish the gateway image (section A1; `GATEWAY_EGRESS_HUB_IMAGE` if it has another name). Publish it for every platform your users run:

```bash
docker buildx build --platform linux/arm64,linux/amd64 -f deploy/egress-gateway/Dockerfile -t IMAGE --push .
```

Users then add gateways on the page "My gateways": it gives them one command with a single-use token. Nothing else is needed on the sub2api side. Their proxy appears in admin, can be assigned to accounts, and its route cannot be edited. A disabled user's gateways are cut off within 30 seconds.

### Accounts added by users

Set `CREDENTIALS_ENCRYPTION_KEY` (`openssl rand -hex 32`) and `GATEWAY_EGRESS_HUB_ACCOUNTS_ENABLED=true`. Before the first start with the key:

1. **Back up the database.** Stored secrets are encrypted at that start, all or none.
2. **Keep the key somewhere other than the database and its backups**, such as a password manager. Without it no stored credential can be read, and sub2api refuses to start.
3. Delete older backups and dumps afterwards: they still hold plain secrets.

Check with `sub2api -credentials status`. To undo it, stop the server and run `sub2api -credentials decrypt` with the key set, then remove the key. An older version of sub2api cannot read encrypted credentials, so decrypt before downgrading. A later migration that edits secrets in SQL would need the same care.

Users then add Claude accounts on "My accounts". Each account is private to its user, uses one of their gateways, and fails when that gateway is offline. Deleting an account or a user deletes the stored credentials (users within 30 seconds); usage history stays. Their use of their own accounts is billed at `GATEWAY_EGRESS_HUB_PRIVATE_RATE_MULTIPLIER`.

You hold other people's provider sign-ins. The page tells them so before they add one.

The sections below list a gateway in the configuration instead, for the operator's own machines.

## C1. Gateway

```bash
docker run --rm -v egress-state:/var/lib/egress-gateway sub2api-egress-gateway keygen   # prints the public key
docker run -d --name egress-gateway --restart unless-stopped --stop-timeout 70 \
  -v egress-state:/var/lib/egress-gateway \
  -e EGRESS_HUB_URL=https://sub2.example.com -e EGRESS_DEVICE=mini1 \
  -e EGRESS_ALLOWED_HOSTS=api.anthropic.com,platform.claude.com,claude.ai,api64.ipify.org \
  sub2api-egress-gateway
```

Keep the volume: a new key must be registered again. The allowlist belongs to the gateway; sub2api cannot change it.

## C2. sub2api

```bash
GATEWAY_EGRESS_HUB_DEVICES=mini1:20001:PUBLIC_KEY:PASSWORD     # comma separated; openssl rand -hex 24
GATEWAY_EGRESS_REQUIRE_PROXY=true
```

Restart, then add an HTTP proxy in admin: host `127.0.0.1`, port `20001`, user `sub2api`, that password, no expiry, fallback `none`. Ports must be free inside the sub2api container; do not publish them.

The reverse proxy must pass WebSocket upgrades and the original `Host`. Caddy does both. nginx needs `proxy_set_header Host $host` and the usual `Upgrade` headers. A Caddy reload closes WebSockets unless `stream_close_delay` is set in `reverse_proxy`.

## C3. Measure it before using accounts

`egress-loadtest` runs the hub and a mock model on one port, so no provider is involved. Use a spare host name that points at it, and allow that name in the gateway for the test.

```bash
cd backend && go build ./cmd/egress-loadtest
./egress-loadtest -listen 127.0.0.1:8090 -target https://egtest.example.com -device mini1:20001:PUBLIC_KEY:PASSWORD
```

The upload speed decides. Roughly: Mbps = requests per second x prompt MB x 8 + active streams x 0.04. Keep the sum of account concurrency on a gateway below what it handled here without failures.

# Problems

| Symptom | Cause |
|---|---|
| All calls through one gateway fail | It or its tunnel is down; there is no direct fallback. Check `GET /healthz`. |
| `egress tunnel … unavailable` | The tunnel did not answer CONNECT. `failed moments ago` means it is being skipped for a few seconds. |
| `account has no proxy and gateway.egress.require_proxy is set`, or `egress-proxy-required.invalid` | Assign a proxy to that account. |
| `Forbidden` in upstream errors | Host missing from `EGRESS_ALLOWED_HOSTS`; the gateway logs `destination denied`. |
| `egress gateway only carries https/wss targets` | The upstream is plain `http`; add its host to the bypass list. |
| sub2api does not start | Invalid URL: it must be `http` or `https` and include a port. |
| `gateway is offline` | A dial-out gateway has been disconnected for more than 5 s. |
| `no data connection available in time` | Its uplink is saturated, or 512 connections are in use. Lower the concurrency of its accounts. |
| `bad signature for host` in sub2api's log | The reverse proxy changes `Host`, or the public key is wrong. |
| Streams cut when the gateway restarts | They outlived `EGRESS_DRAIN_TIMEOUT`. |
