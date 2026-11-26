package service

import (
	"context"
	"net/http"

	"github.com/Wei-Shaw/sub2api/internal/pkg/egress"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

// ErrProxyUnavailable is returned when a configured proxy cannot be used. The call
// must not be made without it: the provider would see another address.
var ErrProxyUnavailable = infraerrors.New(http.StatusServiceUnavailable, "PROXY_UNAVAILABLE", "the configured proxy is not available")

// proxyURLByID returns the URL of a configured proxy, or "" if none is configured.
func proxyURLByID(ctx context.Context, repo ProxyRepository, id *int64) (string, error) {
	if id == nil {
		return "", nil
	}
	if repo == nil {
		return "", ErrProxyUnavailable
	}
	proxy, err := repo.GetByID(ctx, *id)
	if err != nil {
		return "", ErrProxyUnavailable.WithCause(err)
	}
	if proxy == nil {
		return "", ErrProxyUnavailable
	}
	return proxy.URL(), nil
}

// proxyURLOrBlocked is for callers that cannot report an error: without the proxy
// they get one that never works.
func proxyURLOrBlocked(ctx context.Context, repo ProxyRepository, id *int64) string {
	url, err := proxyURLByID(ctx, repo, id)
	if err != nil {
		return egress.BlockedProxyURL
	}
	return url
}

// MissingProxy stands in for a proxy that an account refers to but that no longer
// exists, so that the account fails instead of calling directly.
func MissingProxy(id int64) *Proxy {
	return &Proxy{
		ID: id, Name: "(missing)", Protocol: "http", Host: egress.BlockedProxyHost, Port: egress.BlockedProxyPort,
		Status: "inactive", FallbackMode: FallbackModeNone,
	}
}
