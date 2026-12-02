package allregions

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// setProxy overrides the proxy lookup. Tests using it must not run in parallel.
func setProxy(t *testing.T, u *url.URL) {
	t.Helper()
	orig := proxyFromEnvironment
	proxyFromEnvironment = func(*http.Request) (*url.URL, error) { return u, nil }
	t.Cleanup(func() { proxyFromEnvironment = orig })
}

func TestResolveAddrsKeepsHostnameWithProxy(t *testing.T) {
	setProxy(t, &url.URL{Scheme: "http", Host: "proxy.invalid:3128"})
	log := zerolog.Nop()

	addrs := ResolveAddrs([]string{"region1.v2.argotunnel.com:7844", "host.invalid:1234"}, &log)
	require.Len(t, addrs, 2)
	assert.Equal(t, "region1.v2.argotunnel.com:7844", addrs[0].Host)
	assert.Equal(t, 7844, addrs[0].TCP.Port)
	assert.Equal(t, "host.invalid:1234", addrs[1].Host)
	assert.Equal(t, 1234, addrs[1].TCP.Port)
}

func TestResolveAddrsInvalidAddrWithProxy(t *testing.T) {
	setProxy(t, &url.URL{Scheme: "http", Host: "proxy.invalid:3128"})
	log := zerolog.Nop()

	assert.Empty(t, ResolveAddrs([]string{"no-port"}, &log))
}

func TestResolveEdgeUsesWellKnownHostnamesWithProxy(t *testing.T) {
	setProxy(t, &url.URL{Scheme: "http", Host: "proxy.invalid:3128"})
	log := zerolog.Nop()

	for region, want := range map[string][2]string{
		"":   {"region1.v2.argotunnel.com:7844", "region2.v2.argotunnel.com:7844"},
		"us": {"us-region1.v2.argotunnel.com:7844", "us-region2.v2.argotunnel.com:7844"},
	} {
		regions, err := ResolveEdge(&log, region, Auto)
		require.NoError(t, err)
		a1 := regions.GetUnusedAddr(nil, 0)
		a2 := regions.GetUnusedAddr(nil, 1)
		require.NotNil(t, a1)
		require.NotNil(t, a2)
		assert.ElementsMatch(t, want[:], []string{a1.Host, a2.Host})
	}
}
