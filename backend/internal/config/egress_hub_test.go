package config

import (
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

func TestEgressHubDevicesFromEnv(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	const key = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	t.Setenv("JWT_SECRET", "0123456789abcdef0123456789abcdef")
	t.Setenv("GATEWAY_EGRESS_HUB_DEVICES", "mini1:20001:"+key+":0123456789abcdef01234567,mini2:20002:"+key+":0123456789abcdef01234567")
	cfg, err := Load()
	require.NoError(t, err)
	require.Len(t, cfg.Gateway.Egress.Hub.Devices, 2)
	t.Setenv("GATEWAY_EGRESS_HUB_DEVICES", "broken")
	_, err = Load()
	require.ErrorContains(t, err, "gateway.egress.hub")
}
