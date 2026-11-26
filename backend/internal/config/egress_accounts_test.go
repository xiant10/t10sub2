package config

import (
	"strings"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

func TestUserAccountsRequirements(t *testing.T) {
	base := map[string]string{
		"JWT_SECRET": "0123456789abcdef0123456789abcdef", "GATEWAY_EGRESS_HUB_ENABLED": "true", "GATEWAY_EGRESS_REQUIRE_PROXY": "true",
		"GATEWAY_EGRESS_HUB_ACCOUNTS_ENABLED": "true", "CREDENTIALS_ENCRYPTION_KEY": strings.Repeat("ab", 32),
	}
	load := func(t *testing.T, over map[string]string) error {
		viper.Reset()
		t.Cleanup(viper.Reset)
		for k, v := range base {
			t.Setenv(k, v)
		}
		for k, v := range over {
			t.Setenv(k, v)
		}
		_, err := Load()
		return err
	}
	require.NoError(t, load(t, nil))
	for k, v := range map[string]string{
		"GATEWAY_EGRESS_HUB_ENABLED": "false", "GATEWAY_EGRESS_REQUIRE_PROXY": "false", "CREDENTIALS_ENCRYPTION_KEY": "",
		"RUN_MODE": "simple", "GATEWAY_EGRESS_HUB_PRIVATE_RATE_MULTIPLIER": "0",
	} {
		require.Error(t, load(t, map[string]string{k: v}), k)
	}
}
