## 1. Tunnel
- [x] 1.1 `internal/pkg/egresstunnel`: protocol, device authentication
- [x] 1.2 Hub: sessions, idle pool, limits, loopback listeners, retry before the first byte
- [x] 1.3 Agent: dial-out, pool, jittered reconnect
- [x] 1.4 `cmd/egress-gateway`: dial-out mode, key generation, image
- [x] 1.5 `internal/pkg/egress` and OpenAI circuit: hub gateways
- [x] 1.6 `gateway.egress.hub.*` configuration and server wiring
- [x] 1.7 Tests: authentication, limits, failures, end to end through sub2api's HTTP client
- [x] 1.8 Load test against a mock provider: 50, 150, 300 streams; cut connection; hub restart
- [ ] 1.9 Trial on a real Mac over a real network, mock provider first

## 2. User gateways
- [x] 2.1 Tables and repositories
- [x] 2.2 Enrolment endpoint and `join` command
- [x] 2.3 Owner endpoints, proxy record lifecycle, protection against admin edits
- [x] 2.4 Capacity measurement and enforcement
- [x] 2.5 Console page

## 3. User accounts
- [x] 3.1 Encrypt stored credentials, with migration and rollback
- [x] 3.2 OAuth exchange fails closed; sessions bound to user and gateway
- [x] 3.3 `account_owners`, private groups, owner endpoints
- [ ] 3.4 Sharing: consent, shareable types, limits, reserved slots
- [x] 3.5 Console page "My accounts" and disclosure text
- [ ] 3.6 Admin view of account owners
- [ ] 3.7 Other platforms: OpenAI, Gemini, Antigravity, Grok, API keys (the owner check must also cover the OpenAI WebSocket dialer)

## 4. Distribution
- [ ] 4.1 Signed binaries and service install for macOS, Linux, Windows
- [ ] 4.2 Updates and minimum version
