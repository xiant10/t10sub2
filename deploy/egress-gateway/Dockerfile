# Build from the repository root:
#   docker build -f deploy/egress-gateway/Dockerfile -t sub2api-egress-gateway .
ARG GOLANG_IMAGE=golang:1.27.4-alpine
ARG ALPINE_IMAGE=alpine:3.21

FROM --platform=${BUILDPLATFORM} ${GOLANG_IMAGE} AS build
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
ARG GOPROXY
ARG GOSUMDB
WORKDIR /src
# Only what the gateway imports: the standard library and one WebSocket module.
COPY backend/go.mod backend/go.sum ./
COPY backend/cmd/egress-gateway/gateway.go backend/cmd/egress-gateway/main.go backend/cmd/egress-gateway/key.go cmd/egress-gateway/
COPY backend/internal/pkg/egresstunnel/*.go internal/pkg/egresstunnel/
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w -X main.Version=${VERSION}" -o /egress-gateway ./cmd/egress-gateway

FROM ${ALPINE_IMAGE}
RUN adduser -u 1000 -S -D egress && install -d -o egress -m 700 /var/lib/egress-gateway
COPY --from=build /egress-gateway /usr/local/bin/egress-gateway
USER egress
# Device key of the dial-out mode. Keep it: a new key must be registered again.
VOLUME /var/lib/egress-gateway
EXPOSE 8443
ENTRYPOINT ["/usr/local/bin/egress-gateway"]
