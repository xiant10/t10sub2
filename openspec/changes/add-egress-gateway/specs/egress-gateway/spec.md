## Purpose

Route provider calls through a remote tunnel gateway without exposing credentials or prompts to it.

## ADDED Requirements

### Requirement: Default egress routing
When `gateway.egress.proxy_url` is set, covered provider calls without an account proxy MUST go through the gateway. An account proxy MUST take precedence. When it is empty and `require_proxy` is off, calls without an account proxy MUST go direct as before.

#### Scenario: Account without a proxy
- **WHEN** an account without a proxy calls an https provider
- **THEN** t10sub2 MUST open a CONNECT tunnel through the gateway and complete provider TLS itself

#### Scenario: Account with a proxy
- **WHEN** the account has its own proxy
- **THEN** that proxy MUST be used and the gateway MUST NOT be contacted

### Requirement: No silent direct fallback
A gateway failure MUST fail the call. A default gateway failure MUST NOT bench the account. With `require_proxy`, a call with no account proxy and no default gateway MUST fail.

#### Scenario: Pinned account loses its proxy
- **WHEN** `require_proxy` is set and an account has no proxy
- **THEN** the call MUST fail and nothing MUST be sent to the provider

#### Scenario: Gateway down
- **WHEN** the gateway refuses connections
- **THEN** the call MUST fail without a direct attempt
- **THEN** the account MUST remain schedulable

### Requirement: Dead tunnels fail fast and stay isolated
An HTTP proxy that does not answer CONNECT MUST fail within 15 seconds. After a tunnel failure, calls through that tunnel MUST fail at once until one call has probed it. Accounts pinned to it MUST be unscheduled for 30 seconds. Other tunnels MUST NOT be affected.

#### Scenario: Silent tunnel
- **WHEN** the proxy accepts the connection and never answers
- **THEN** the first call MUST fail within 15 seconds and the next MUST fail without dialing
- **THEN** accounts on other tunnels MUST keep working

#### Scenario: Client cancels
- **WHEN** the client cancels during CONNECT
- **THEN** the tunnel MUST NOT be marked as failed

### Requirement: Calls are unchanged by the gateway
A call through a gateway MUST present the provider with the same TLS offer, HTTP version, headers and body as a direct call.

#### Scenario: Same call on both routes
- **WHEN** the same call is made directly and through an `http://` gateway
- **THEN** the provider MUST receive the same request, apart from values that are random per connection

#### Scenario: HTTP/2 errors through a tunnel
- **WHEN** HTTP/2 errors repeat through one of our tunnels
- **THEN** t10sub2 MUST keep using HTTP/2

#### Scenario: Custom base URL
- **WHEN** an account pinned to a tunnel has a custom base URL
- **THEN** the request MUST NOT contain the tunnel's address or password

### Requirement: Plain-text targets are refused
A non-bypassed `http` or `ws` target MUST be refused. Loopback and private literal addresses MUST bypass the gateway.

#### Scenario: Plain-text target
- **WHEN** the target is `http://host.example` and it is not bypassed
- **THEN** the call MUST fail and nothing MUST be sent to the gateway

### Requirement: Gateway access control
The gateway MUST accept only authenticated CONNECT requests to allowlisted hosts on port 443, and MUST refuse destinations that resolve to non-public addresses.

#### Scenario: Host not allowed
- **WHEN** an authenticated client requests a host outside the allowlist
- **THEN** the gateway MUST answer 403 without connecting

#### Scenario: Missing or wrong credentials
- **WHEN** credentials are missing or wrong
- **THEN** the gateway MUST answer 407 without connecting
