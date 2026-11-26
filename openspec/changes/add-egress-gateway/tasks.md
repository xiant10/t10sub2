## 1. sub2api
- [x] 1.1 `internal/pkg/egress`: settings, precedence, bypass, plain-text refusal
- [x] 1.2 `gateway.egress.*` config, validation, environment variables, startup wiring
- [x] 1.3 HTTP upstream (both TLS modes) and OpenAI WebSocket
- [x] 1.4 OAuth, usage, quota, Vertex, batch image and plugin paths
- [x] 1.5 Gateway failures do not bench accounts; ops attribution
- [x] 1.6 CONNECT timeout, per-tunnel breaker, 30 s cooldown
- [x] 1.7 `require_proxy`; batch images use the account proxy; https target for the proxy test
- [x] 1.8 Tunnels keep HTTP/2 and are not named to custom upstreams

## 2. Gateway
- [x] 2.1 `cmd/egress-gateway`
- [x] 2.2 Dockerfile, compose file, example environment
- [x] 2.3 boxhop: `egress-gateway` app and private relay ports

## 3. Verification
- [x] 3.1 Unit tests for routing, failure handling and the gateway
- [x] 3.2 Built image reaches Anthropic and OpenAI over verified TLS; denies other hosts and bad passwords
- [x] 3.3 Two gateways behind rathole (Noise) in Docker: frozen link, gateway down and client down on one leave the other working, and all recover
- [x] 3.4 Provider receives the same TLS offer and request directly and through the gateway (HTTP modes, fingerprint, WebSocket handshake)
- [ ] 3.5 Real Mac minis, real account: streaming, WebSocket and token refresh end to end
- [ ] 3.6 `golangci-lint run ./...` and integration tests (CI)
