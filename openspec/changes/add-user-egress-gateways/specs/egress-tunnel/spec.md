## Purpose

Carry provider connections to gateways behind NAT, without inbound access or per-gateway work on the VM.

## ADDED Requirements

### Requirement: Dial-out only
A gateway MUST connect to t10sub2 over HTTPS and MUST NOT need an inbound port. Plain HTTP MUST be refused except to a loopback address.

#### Scenario: Gateway behind NAT
- **WHEN** an enrolled gateway starts behind NAT
- **THEN** accounts using its proxy MUST reach the provider through it

#### Scenario: Plain HTTP
- **WHEN** the configured hub is `http://` and not loopback
- **THEN** the gateway MUST refuse to start

### Requirement: Device authentication
The hub MUST admit a control connection only after the device proves possession of its registered key for this hub's host name. A data connection MUST present the ticket of a live control session.

#### Scenario: Wrong key
- **WHEN** a device signs with another key, or for another host name
- **THEN** the hub MUST close the connection and the gateway MUST stay offline

#### Scenario: Invalid ticket
- **WHEN** a data connection presents no ticket or an old one
- **THEN** the hub MUST refuse it

### Requirement: One data connection per provider connection
Each provider connection MUST use its own data connection. Idle connections MUST be kept ready and replaced when used.

#### Scenario: Hundreds of streams
- **WHEN** 300 streams run through one gateway
- **THEN** all MUST complete, and closing one data connection MUST affect only its own stream

#### Scenario: Gateway sends first
- **WHEN** a gateway sends on an unused data connection
- **THEN** the hub MUST close that connection

### Requirement: Limits
The hub MUST limit data connections per gateway and in total. A call that gets no connection in time MUST fail without affecting other calls.

#### Scenario: Pool exhausted
- **WHEN** every allowed connection is in use
- **THEN** the next call MUST wait at most 8 seconds and then fail
- **THEN** the account MUST NOT be benched

### Requirement: Isolated failures
Only loss of the control connection beyond the grace period MUST mark a gateway as down. A failed data connection MUST NOT.

#### Scenario: Stale data connection
- **WHEN** a data connection breaks before the gateway's first answer byte
- **THEN** the hub MUST retry once on another one

#### Scenario: Gateway goes offline
- **WHEN** the control connection is lost for longer than the grace period
- **THEN** new calls MUST fail at once and its accounts MUST be unscheduled for 30 seconds
- **THEN** other gateways MUST NOT be affected

#### Scenario: Short control loss
- **WHEN** the control connection is lost and returns within the grace period
- **THEN** running streams MUST continue and no account MUST be benched

#### Scenario: Revocation
- **WHEN** a gateway is revoked
- **THEN** its connections MUST close at once and it MUST NOT reconnect

### Requirement: Gateway-side protection
The gateway MUST apply its own allowlist, port and public-address checks. The hub MUST NOT be able to change them.

#### Scenario: Host outside the allowlist
- **WHEN** the hub asks for a host outside the gateway's allowlist
- **THEN** the gateway MUST answer 403 without connecting
