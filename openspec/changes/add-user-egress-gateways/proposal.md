## Why

`add-egress-gateway` pins accounts to remote gateways, but every gateway needs rathole, a relay port, a token and a proxy record, all set up by the operator. We want other people to run their own gateway and link the accounts they add to it, without any work on the sub2api VM. One gateway must carry hundreds of concurrent requests.

## What Changes

- **Built-in tunnel.** The gateway dials out to sub2api over HTTPS/WebSocket. No rathole, ports, domain or inbound access on the gateway side.
- **Many connections.** One control connection, plus a pool with one data connection per provider connection.
- **Self-service gateways.** A console user creates a single-use token and runs one command. Ownership, status, capacity and revocation are theirs.
- **Self-service accounts.** Users add accounts they own, linked to their own gateway. Today only admins can add accounts, and accounts have no owner.
- **Sharing by consent.** Accounts are private by default. The owner may share an account whose provider terms allow serving other users.
- **Fixes this needs:** sign-in must not bypass the chosen gateway; provider tokens must not reach the browser; stored credentials must be encrypted; one lost connection must not bench a whole gateway's accounts.

## Capabilities

### New Capabilities
- `egress-tunnel`: hub, dial-out gateway, connection pool, failure handling.
- `user-gateways`: enrolment, ownership, capacity, revocation.
- `user-accounts`: owner-scoped accounts, gateway linking, sharing.

## Impact

- **Backend**: new `internal/pkg/egresstunnel`; `cmd/egress-gateway` gains a dial-out mode; small changes in `internal/pkg/egress`, the OpenAI stream circuit and `cmd/server`.
- **Database** (phases 2 and 3): new tables only. Ownership is not added to `accounts` or `proxies`, to keep upstream merges simple.
- **API and frontend** (phases 2 and 3): new user endpoints and console pages. Admin routes keep working.
- **Operations**: the operator becomes custodian of other people's provider credentials.

## Non-Goals

- Hiding account sharing from providers, or imitating other clients or networks. A gateway changes the route, nothing else.
- Sharing accounts whose provider terms do not allow it, including personal subscription logins.
- Moving an account to another gateway when its own is down.
- Several sub2api replicas. The hub is in-process; one replica owns all tunnels.
