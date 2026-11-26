package main

import (
	"crypto/ed25519"
	"fmt"
	"net"
	"net/url"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/egress"
	"github.com/Wei-Shaw/sub2api/internal/pkg/egresstunnel"
	"github.com/stretchr/testify/require"
)

func TestStartEgressHub(t *testing.T) {
	hub, err := startEgressHub(config.GatewayEgressHubConfig{})
	require.NoError(t, err)
	require.Nil(t, hub)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	tcp, ok := ln.Addr().(*net.TCPAddr)
	require.True(t, ok)
	pub, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	raw := fmt.Sprintf("mini1:%d:%s:0123456789abcdef01234567", tcp.Port, egresstunnel.EncodeKey(pub))

	cfg := config.GatewayEgressHubConfig{Devices: []string{raw}}
	_, err = startEgressHub(cfg) // the port is taken
	require.Error(t, err)
	require.NoError(t, ln.Close())
	hub, err = startEgressHub(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { hub.Close(); egress.SetManaged(nil) })
	require.True(t, egress.IsManaged(&url.URL{Scheme: "http", Host: ln.Addr().String()}))
}
