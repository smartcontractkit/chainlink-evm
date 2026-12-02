package main

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	evmcfg "github.com/smartcontractkit/chainlink-evm/pkg/config/toml"
)

func TestSanitizeURLs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "https url with path",
			in:   `Post "https://test-cl-03.test.xyz/dOnOtLeAkAnyOfThis/doNotLeak/test/mainnet/": context deadline exceeded`,
			want: `Post "[REDACTED URL]": context deadline exceeded`,
		},
		{
			name: "http url with path",
			in:   `Post "http://secret.com/doNotLeak/": context deadline exceeded`,
			want: `Post "[REDACTED URL]": context deadline exceeded`,
		},
		{
			name: "ws url with path",
			in:   `dial "ws://secret.com/doNotLeak/": context deadline exceeded`,
			want: `dial "[REDACTED URL]": context deadline exceeded`,
		},
		{
			name: "wss url with path",
			in:   `dial "wss://secret.com/doNotLeak/": context deadline exceeded`,
			want: `dial "[REDACTED URL]": context deadline exceeded`,
		},
		{
			name: "https url with user info",
			in:   `Post "https://user:pass@secret.com/": context deadline exceeded`,
			want: `Post "[REDACTED URL]": context deadline exceeded`,
		},
		{
			name: "url with apostrophe",
			in:   `parse "https://rpc.example/tenant'blue/SECRET/%zz": invalid URL escape`,
			want: `parse "[REDACTED URL]": invalid URL escape`,
		},
		{
			name: "multiple urls",
			in:   `primary http://secret.com/doNotLeak/ fallback wss://secret.com/doNotLeak/ failed`,
			want: `primary [REDACTED URL] fallback [REDACTED URL] failed`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := sanitizeURLs(tt.in)
			require.Equal(t, tt.want, got)
			require.NotContains(t, got, "doNotLeak")
			require.NotContains(t, got, "user:pass")
			require.NotContains(t, got, "secret.com")
		})
	}
}

func TestDecodePluginConfig_ScrubsURLsFromError(t *testing.T) {
	t.Parallel()

	const secret = "dOnOtLeAkAnyOfThis"
	// The first URL fails to parse, so the decoder quotes it. The second URL is
	// valid and would only leak if the raw TOML document were attached.
	configTOML := fmt.Sprintf(`
[EVM]
ChainID = '1'

[[EVM.Nodes]]
Name = 'broken'
HTTPURL = 'https://user:pass@secret.example/%s/%%zz'

[[EVM.Nodes]]
Name = 'other'
HTTPURL = 'https://other.example/%s'
WSURL = 'wss://other.example/%s'
`, secret, secret, secret)

	var cfg struct {
		EVM evmcfg.EVMConfig
	}
	err := decodePluginConfig(configTOML, &cfg)
	require.Error(t, err)
	require.ErrorContains(t, err, "failed to decode config toml")
	require.Contains(t, err.Error(), "[REDACTED URL]")
	require.NotContains(t, err.Error(), secret)
	require.NotContains(t, err.Error(), "user:pass")
	require.NotContains(t, err.Error(), "secret.example")
	require.NotContains(t, err.Error(), "other.example")
	require.NotContains(t, err.Error(), "Name = 'other'")
}

func TestDecodePluginConfig_ScrubsURLsInStrictError(t *testing.T) {
	t.Parallel()

	const secret = "dOnOtLeAkAnyOfThis"
	configTOML := fmt.Sprintf(`
[EVM]
ChainID = '1'

[[EVM.Nodes]]
Name = 'primary'
HTTPURL = 'https://secret.example/%s?api_key=%s'
TotallyUnknown = 'x'
`, secret, secret)

	var cfg struct {
		EVM evmcfg.EVMConfig
	}
	err := decodePluginConfig(configTOML, &cfg)
	require.Error(t, err)
	require.Contains(t, err.Error(), "[REDACTED URL]")
	require.Contains(t, err.Error(), "HTTPURL")
	require.NotContains(t, err.Error(), secret)
	require.NotContains(t, err.Error(), "secret.example")
	require.NotContains(t, err.Error(), "api_key="+secret)
}

func TestDecodePluginConfig_ScrubsURLsWithApostrophe(t *testing.T) {
	t.Parallel()

	// A TOML basic string lets the URL contain an apostrophe.
	configTOML := `
[EVM]
ChainID = '1'

[[EVM.Nodes]]
Name = 'broken'
HTTPURL = "https://rpc.example/tenant'blue/SECRET/%zz"
`
	var cfg struct {
		EVM evmcfg.EVMConfig
	}
	err := decodePluginConfig(configTOML, &cfg)
	require.Error(t, err)
	require.Contains(t, err.Error(), "[REDACTED URL]")
	require.NotContains(t, err.Error(), "SECRET")
	require.NotContains(t, err.Error(), "blue")
	require.NotContains(t, err.Error(), "rpc.example")
}
