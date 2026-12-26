package allregions

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func (ea *EdgeAddr) String() string {
	return fmt.Sprintf("%s-%s", ea.TCP, ea.UDP)
}

func TestEdgeDiscovery(t *testing.T) {
	mockAddrs := newMockAddrs(19, 2, 5)
	originalSRV, originalIP := netLookupSRV, netLookupIP
	t.Cleanup(func() { netLookupSRV, netLookupIP = originalSRV, originalIP })
	lookupSRV, lookupIP := mockNetLookupSRV(mockAddrs), mockNetLookupIP(mockAddrs)
	netLookupSRV = func(_ context.Context, service, proto, name string) (string, []*net.SRV, error) {
		return lookupSRV(service, proto, name)
	}
	netLookupIP = func(_ context.Context, host string) ([]net.IPAddr, error) {
		ips, err := lookupIP(host)
		if err != nil {
			return nil, err
		}
		addrs := make([]net.IPAddr, len(ips))
		for i, ip := range ips {
			addrs[i] = net.IPAddr{IP: ip}
		}
		return addrs, nil
	}

	expectedAddrSet := map[string]bool{}
	for _, addrs := range mockAddrs.addrMap {
		for _, addr := range addrs {
			expectedAddrSet[addr.String()] = true
		}
	}

	l := zerolog.Nop()
	addrLists, err := EdgeDiscovery(t.Context(), &l, "")
	require.NoError(t, err)
	actualAddrSet := map[string]bool{}
	for _, addrs := range addrLists {
		for _, addr := range addrs {
			actualAddrSet[addr.String()] = true
		}
	}

	assert.Equal(t, expectedAddrSet, actualAddrSet)
}

func TestEdgeDiscoveryDoesNotFallBackAfterCancellation(t *testing.T) {
	originalSRV, originalFallback := netLookupSRV, fallbackLookupSRV
	t.Cleanup(func() { netLookupSRV, fallbackLookupSRV = originalSRV, originalFallback })

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	netLookupSRV = func(lookupCtx context.Context, _, _, _ string) (string, []*net.SRV, error) {
		cancel()
		return "", nil, lookupCtx.Err()
	}
	fallbackLookupSRV = func(context.Context, string, string, string) (string, []*net.SRV, error) {
		t.Error("canceled discovery must not start a DoT lookup")
		return "", nil, context.Canceled
	}
	l := zerolog.Nop()
	_, err := EdgeDiscovery(ctx, &l, "")
	require.ErrorIs(t, err, context.Canceled)
}

func TestEdgeDiscoveryReturnsCancellationDuringFallback(t *testing.T) {
	originalSRV, originalFallback := netLookupSRV, fallbackLookupSRV
	t.Cleanup(func() { netLookupSRV, fallbackLookupSRV = originalSRV, originalFallback })

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	netLookupSRV = func(context.Context, string, string, string) (string, []*net.SRV, error) {
		return "", nil, errors.New("system resolver failed")
	}
	fallbackLookupSRV = func(ctx context.Context, _, _, _ string) (string, []*net.SRV, error) {
		cancel()
		return "", nil, ctx.Err()
	}
	log := zerolog.Nop()
	_, err := EdgeDiscovery(ctx, &log, "")
	require.ErrorIs(t, err, context.Canceled)
}

func TestResolveAddrsPreservesExplicitIPv6Zone(t *testing.T) {
	t.Parallel()
	log := zerolog.Nop()
	addrs := ResolveAddrs([]string{"[fe80::1%test0]:7844"}, &log)
	require.Len(t, addrs, 1)
	require.Equal(t, V6, addrs[0].IPVersion)
	require.Equal(t, "[fe80::1%test0]:7844", addrs[0].TCP.String())
	require.Equal(t, "[fe80::1%test0]:7844", addrs[0].UDP.String())
}
