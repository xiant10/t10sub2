package credcrypt

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSealOpen(t *testing.T) {
	s, err := New(strings.Repeat("ab", 32))
	require.NoError(t, err)
	other, err := New(strings.Repeat("cd", 32))
	require.NoError(t, err)
	require.NotEqual(t, s.KeyID(), other.KeyID())

	for _, v := range []string{"x", "sk-ant-secret", strings.Repeat("長", 5000), "enc:v1:looks-sealed", "  spaces "} {
		sealed := s.Seal("api_key", v)
		require.NotContains(t, sealed, v)
		require.True(t, strings.HasPrefix(sealed, Prefix+s.KeyID()+":"))
		require.Equal(t, sealed, s.Seal("api_key", v), "deterministic")
		require.NotEqual(t, sealed, s.Seal("refresh_token", v), "bound to its field")
		got, err := s.Open("api_key", sealed)
		require.NoError(t, err)
		require.Equal(t, v, got)
		_, err = s.Open("refresh_token", sealed)
		require.ErrorIs(t, err, ErrWrongKey)
		_, err = other.Open("api_key", sealed)
		require.ErrorIs(t, err, ErrWrongKey)
		_, err = s.Open("api_key", sealed[:len(sealed)-2]+"AA")
		require.ErrorIs(t, err, ErrWrongKey)
	}
	require.NotEqual(t, s.Seal("ab", "c"), s.Seal("a", "bc"))
	got, err := s.Open("api_key", "plain")
	require.NoError(t, err)
	require.Equal(t, "plain", got)
	for _, bad := range []string{Prefix, Prefix + s.KeyID(), Prefix + s.KeyID() + ":", Prefix + s.KeyID() + ":!!", Prefix + s.KeyID() + ":AAAA"} {
		_, err := s.Open("api_key", bad)
		require.ErrorIs(t, err, ErrWrongKey, bad)
	}
	for _, bad := range []string{"", "zz", strings.Repeat("ab", 31), strings.Repeat("ab", 33)} {
		_, err := New(bad)
		require.Error(t, err)
	}
}
