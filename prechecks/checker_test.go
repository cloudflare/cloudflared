package prechecks

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"math"
	"net"
	"net/http/httptest"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/quic-go/quic-go"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/cloudflare/cloudflared/connection"
	"github.com/cloudflare/cloudflared/connection/dialopts"
	cfdcrypto "github.com/cloudflare/cloudflared/crypto"
	"github.com/cloudflare/cloudflared/edgediscovery/allregions"
	"github.com/cloudflare/cloudflared/features"
	"github.com/cloudflare/cloudflared/mocks"
	cfdquic "github.com/cloudflare/cloudflared/quic"
)

const (
	emptyCert = ""
)

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// twoRegionAddrs returns a two-group [][]*EdgeAddr with one IPv4 address per
// region. Used by tests that only need to exercise the V4 path.
func twoRegionAddrs() [][]*allregions.EdgeAddr {
	makeV4 := func(ip string) *allregions.EdgeAddr {
		parsed := net.ParseIP(ip)
		return &allregions.EdgeAddr{
			TCP:       &net.TCPAddr{IP: parsed, Port: 7844},
			UDP:       &net.UDPAddr{IP: parsed, Port: 7844},
			IPVersion: allregions.V4,
		}
	}
	return [][]*allregions.EdgeAddr{
		{makeV4("1.2.3.4")},
		{makeV4("5.6.7.8")},
	}
}

// twoRegionAddrsBothFamilies returns a two-group [][]*EdgeAddr with one IPv4
// and one IPv6 address per region, used by per-family probe tests.
func twoRegionAddrsBothFamilies() [][]*allregions.EdgeAddr {
	makeAddr := func(ip string, v allregions.EdgeIPVersion) *allregions.EdgeAddr {
		parsed := net.ParseIP(ip)
		return &allregions.EdgeAddr{
			TCP:       &net.TCPAddr{IP: parsed, Port: 7844},
			UDP:       &net.UDPAddr{IP: parsed, Port: 7844},
			IPVersion: v,
		}
	}
	return [][]*allregions.EdgeAddr{
		{makeAddr("1.2.3.4", allregions.V4), makeAddr("2001:db8::1", allregions.V6)},
		{makeAddr("5.6.7.8", allregions.V4), makeAddr("2001:db8::2", allregions.V6)},
	}
}

// nopConn is a net.Conn whose Close() is a no-op, used as the success value
// for TCP and management dial mocks.
type nopConn struct{ net.Conn }

func (nopConn) Close() error { return nil }

// requireStatuses asserts the probe statuses in report.Results match
// expected (in order), failing immediately on length mismatch.
func requireStatuses(t *testing.T, report Report, expected ...Status) {
	t.Helper()
	require.Len(t, report.Results, len(expected))
	for i, want := range expected {
		got := report.Results[i].ProbeStatus
		assert.Equalf(t, want, got,
			"result[%d] (%s/%s): got %s, want %s",
			i, report.Results[i].Component, report.Results[i].Target, got, want)
	}
}

func nopLogger() *zerolog.Logger {
	l := zerolog.Nop()
	return &l
}

// newFakeQUICConn creates a mock QUIC connection with CloseWithError
// expectation pre-configured so gomock does not fail at runtime.
func newFakeQUICConn(ctrl *gomock.Controller) *mocks.MockQUICConnection {
	conn := mocks.NewMockQUICConnection(ctrl)
	conn.EXPECT().CloseWithError(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	return conn
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

// TestRun_AllPass verifies that when all probes succeed the report contains
// 7 rows: 2 DNS + 2 QUIC (one per region) + 2 HTTP/2 (one per region) + 1 API.
func TestRun_AllPass(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)

	dns := mocks.NewMockDNSResolver(ctrl)
	tcp := mocks.NewMockTCPDialer(ctrl)
	quicD := mocks.NewMockQUICDialer(ctrl)
	mgmt := mocks.NewMockManagementDialer(ctrl)
	fakeQUICConn := newFakeQUICConn(ctrl)

	dns.EXPECT().Resolve(gomock.Any(), gomock.Any()).Return(twoRegionAddrs(), nil)
	// twoRegionAddrs has 2 regions × 1 V4 address each = 2 dials per transport.
	tcp.EXPECT().DialEdge(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nopConn{}, nil).Times(2)
	quicD.EXPECT().DialQuic(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(fakeQUICConn, nil).Times(2)
	mgmt.EXPECT().DialContext(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nopConn{}, nil)

	report := Run(t.Context(), emptyCert, Config{Timeout: 2 * time.Second, IPVersion: allregions.Auto},
		features.PostQuantumPrefer, nopLogger(), RunDialers{DNSResolver: dns, TCPDialer: tcp, QUICDialer: quicD, ManagementDialer: mgmt})

	// 2 DNS + 2 QUIC + 2 HTTP2 + 1 API = 7 results.
	requireStatuses(t, report, Pass, Pass, Pass, Pass, Pass, Pass, Pass)
	assert.NotEqual(t, uuid.Nil, report.RunID, "RunID must be set")
	require.NotNil(t, report.SuggestedProtocol)
	assert.Equal(t, connection.QUIC, *report.SuggestedProtocol)
	assert.False(t, report.hasHardFail())
	assert.False(t, report.hasWarn())
}

func TestRun_BootstrapProbeTLSQUIC(t *testing.T) {
	t.Parallel()

	http2Edge := newBootstrapProbeTLSServer(t)
	edge, err := quic.ListenAddr("127.0.0.1:0", &tls.Config{
		Certificates: http2Edge.TLS.Certificates,
		NextProtos:   connection.QUIC.ProbeTLSSettings().NextProtos,
		MinVersion:   tls.VersionTLS13,
	}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, edge.Close()) })
	udpAddr, ok := edge.Addr().(*net.UDPAddr)
	require.True(t, ok)
	tcpAddr, ok := http2Edge.Listener.Addr().(*net.TCPAddr)
	require.True(t, ok)
	addr := &allregions.EdgeAddr{TCP: tcpAddr, UDP: udpAddr, IPVersion: allregions.V4}

	ctrl := gomock.NewController(t)
	tcp := mocks.NewMockTCPDialer(ctrl)
	tcp.EXPECT().DialEdge(gomock.Any(), gomock.Any(), gomock.Any(), addr.TCP, gomock.Any()).Return(nopConn{}, nil)
	requireBootstrapProbeTLSPass(t, ctrl, http2Edge.Certificate(), addr, ProbeTypeQUIC, RunDialers{
		TCPDialer:  tcp,
		QUICDialer: &EdgeQUICDialer{},
	})
}

func TestRun_BootstrapProbeTLSHTTP2(t *testing.T) {
	t.Parallel()

	http2Edge := newBootstrapProbeTLSServer(t)
	tcpAddr, ok := http2Edge.Listener.Addr().(*net.TCPAddr)
	require.True(t, ok)
	addr := &allregions.EdgeAddr{
		TCP:       tcpAddr,
		UDP:       &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 7844},
		IPVersion: allregions.V4,
	}

	ctrl := gomock.NewController(t)
	quicDialer := mocks.NewMockQUICDialer(ctrl)
	quicDialer.EXPECT().DialQuic(gomock.Any(), gomock.Any(), gomock.Any(), addr.UDP.AddrPort(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(newFakeQUICConn(ctrl), nil)
	requireBootstrapProbeTLSPass(t, ctrl, http2Edge.Certificate(), addr, ProbeTypeHTTP2, RunDialers{
		TCPDialer:  &EdgeTCPDialer{},
		QUICDialer: quicDialer,
	})
}

func newBootstrapProbeTLSServer(t *testing.T) *httptest.Server {
	t.Helper()

	http2Edge := httptest.NewUnstartedServer(nil)
	http2Edge.EnableHTTP2 = true
	http2Edge.StartTLS()
	t.Cleanup(http2Edge.Close)
	return http2Edge
}

func requireBootstrapProbeTLSPass(t *testing.T, ctrl *gomock.Controller, cert *x509.Certificate, addr *allregions.EdgeAddr, probe ProbeType, dialers RunDialers) {
	t.Helper()

	require.NotEmpty(t, cert.DNSNames)
	probeRoots := x509.NewCertPool()
	probeRoots.AddCert(cert)

	dns := mocks.NewMockDNSResolver(ctrl)
	dns.EXPECT().Resolve(gomock.Any(), "").Return([][]*allregions.EdgeAddr{{addr}}, nil)
	mgmt := mocks.NewMockManagementDialer(ctrl)
	mgmt.EXPECT().DialContext(gomock.Any(), "tcp", targetAPI).Return(nopConn{}, nil)
	dialers.DNSResolver = dns
	dialers.ManagementDialer = mgmt

	report := Run(t.Context(), emptyCert, Config{
		IPVersion:       allregions.IPv4Only,
		ProbeServerName: cert.DNSNames[0],
		EdgeTLSConfigs: map[connection.Protocol]*tls.Config{
			connection.QUIC:  {ServerName: "quic.runtime.example", RootCAs: probeRoots, NextProtos: connection.QUIC.TLSSettings().NextProtos},
			connection.HTTP2: {ServerName: "h2.runtime.example", RootCAs: probeRoots},
		},
	}, features.PostQuantumPrefer, nopLogger(), dialers)
	index := slices.IndexFunc(report.Results, func(result CheckResult) bool { return result.Type == probe })
	require.NotEqual(t, -1, index, "missing %v result", probe)
	result := report.Results[index]
	assert.Equal(t, Pass, result.ProbeStatus, result.Details)
}

func TestRun_EdgeTransportSettings(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name            string
		bindAddr        net.IP
		ipVersion       allregions.ConfigIPVersion
		probeServerName string
	}{
		{name: "unbound", ipVersion: allregions.Auto},
		{name: "IPv4 source", bindAddr: net.ParseIP("192.0.2.10"), ipVersion: allregions.IPv4Only},
		{name: "IPv6 source", bindAddr: net.ParseIP("2001:db8::10"), ipVersion: allregions.IPv6Only, probeServerName: "probe.bootstrap.example"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctrl := gomock.NewController(t)
			dns := mocks.NewMockDNSResolver(ctrl)
			tcp := mocks.NewMockTCPDialer(ctrl)
			quicD := mocks.NewMockQUICDialer(ctrl)
			mgmt := mocks.NewMockManagementDialer(ctrl)
			quicConn := newFakeQUICConn(ctrl)
			const pqMode = features.PostQuantumStrict
			edgeTLS := map[connection.Protocol]*tls.Config{
				connection.QUIC:  {ServerName: "quic.runtime.example", RootCAs: x509.NewCertPool(), NextProtos: []string{"edge-quic"}, MinVersion: tls.VersionTLS13},
				connection.HTTP2: {ServerName: "h2.runtime.example", RootCAs: x509.NewCertPool(), NextProtos: []string{"edge-h2"}, MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS13},
			}
			wantProbeName := "probe.cftunnel.com"
			if tc.probeServerName != "" {
				wantProbeName = tc.probeServerName
			}
			wantTLS := make(map[connection.Protocol]*tls.Config, len(edgeTLS))
			for protocol, base := range edgeTLS {
				effective, err := cfdcrypto.TLSConfigWithCurvePreferences(base, pqMode)
				require.NoError(t, err)
				effective.ServerName = wantProbeName
				wantTLS[protocol] = effective
			}
			cfg := Config{
				IPVersion:       tc.ipVersion,
				EdgeBindAddr:    tc.bindAddr,
				EdgeTLSConfigs:  edgeTLS,
				ProbeServerName: tc.probeServerName,
				QUICConfig: connection.QUICConfigOptions{
					DisablePathMTUDiscovery:    true,
					MaxConnectionReceiveWindow: 16 * 1024 * 1024,
					MaxStreamReceiveWindow:     8 * 1024 * 1024,
				},
			}
			groups := twoRegionAddrsBothFamilies()
			dns.EXPECT().Resolve(gomock.Any(), "").Return(groups, nil)
			for _, group := range groups {
				for _, addr := range group {
					if tc.ipVersion == allregions.IPv4Only && addr.IPVersion != allregions.V4 ||
						tc.ipVersion == allregions.IPv6Only && addr.IPVersion != allregions.V6 {
						continue
					}
					tcp.EXPECT().DialEdge(gomock.Any(), perProbeDialTimeout, wantTLS[connection.HTTP2], addr.TCP, tc.bindAddr).
						Return(nopConn{}, nil)
					quicD.EXPECT().DialQuic(gomock.Any(), connection.NewQUICConfig(addr.UDP.AddrPort(), cfg.QUICConfig),
						wantTLS[connection.QUIC], addr.UDP.AddrPort(), tc.bindAddr, uint8(math.MaxUint8), gomock.Any(),
						dialopts.DialOpts{SkipPortReuse: true}).Return(quicConn, nil)
				}
			}
			mgmt.EXPECT().DialContext(gomock.Any(), "tcp", targetAPI).Return(nopConn{}, nil)

			report := Run(t.Context(), emptyCert, cfg, pqMode, nopLogger(), RunDialers{
				DNSResolver: dns, TCPDialer: tcp, QUICDialer: quicD, ManagementDialer: mgmt,
			})
			requireStatuses(t, report, Pass, Pass, Pass, Pass, Pass, Pass, Pass)
			assert.Equal(t, "quic.runtime.example", edgeTLS[connection.QUIC].ServerName)
			assert.Equal(t, "h2.runtime.example", edgeTLS[connection.HTTP2].ServerName)
		})
	}
}

// TestRun_QUICBlocked verifies that when QUIC is blocked on all regions,
// the report is degraded (warn) and HTTP/2 is the suggested protocol.
func TestRun_QUICBlocked(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)

	dns := mocks.NewMockDNSResolver(ctrl)
	tcp := mocks.NewMockTCPDialer(ctrl)
	quicD := mocks.NewMockQUICDialer(ctrl)
	mgmt := mocks.NewMockManagementDialer(ctrl)

	dns.EXPECT().Resolve(gomock.Any(), gomock.Any()).Return(twoRegionAddrs(), nil)
	tcp.EXPECT().DialEdge(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nopConn{}, nil).AnyTimes()
	quicD.EXPECT().DialQuic(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nil, errors.New("connection refused")).AnyTimes()
	mgmt.EXPECT().DialContext(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nopConn{}, nil)

	report := Run(t.Context(), emptyCert, Config{Timeout: 2 * time.Second, IPVersion: allregions.Auto},
		features.PostQuantumPrefer, nopLogger(), RunDialers{DNSResolver: dns, TCPDialer: tcp, QUICDialer: quicD, ManagementDialer: mgmt})

	// 2 DNS Pass + 2 QUIC Fail + 2 HTTP2 Pass + 1 API Pass.
	requireStatuses(t, report, Pass, Pass, Fail, Fail, Pass, Pass, Pass)
	require.NotNil(t, report.SuggestedProtocol)
	assert.Equal(t, connection.HTTP2, *report.SuggestedProtocol)
	assert.False(t, report.hasHardFail())
	assert.True(t, report.hasWarn())
}

// TestRun_HTTP2Blocked verifies that when HTTP/2 is blocked on all regions,
// the report is degraded (warn) and QUIC is the suggested protocol.
func TestRun_HTTP2Blocked(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)

	fakeQUICConn := newFakeQUICConn(ctrl)
	dns := mocks.NewMockDNSResolver(ctrl)
	tcp := mocks.NewMockTCPDialer(ctrl)
	quicD := mocks.NewMockQUICDialer(ctrl)
	mgmt := mocks.NewMockManagementDialer(ctrl)

	dns.EXPECT().Resolve(gomock.Any(), gomock.Any()).Return(twoRegionAddrs(), nil)
	tcp.EXPECT().DialEdge(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nil, errors.New("connection refused")).AnyTimes()
	quicD.EXPECT().DialQuic(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(fakeQUICConn, nil).AnyTimes()
	mgmt.EXPECT().DialContext(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nopConn{}, nil)

	report := Run(t.Context(), emptyCert, Config{Timeout: 2 * time.Second, IPVersion: allregions.Auto},
		features.PostQuantumPrefer, nopLogger(), RunDialers{DNSResolver: dns, TCPDialer: tcp, QUICDialer: quicD, ManagementDialer: mgmt})

	// 2 DNS Pass + 2 QUIC Pass + 2 HTTP2 Fail + 1 API Pass.
	requireStatuses(t, report, Pass, Pass, Pass, Pass, Fail, Fail, Pass)
	require.NotNil(t, report.SuggestedProtocol)
	assert.Equal(t, connection.QUIC, *report.SuggestedProtocol)
	assert.False(t, report.hasHardFail())
	assert.True(t, report.hasWarn())
}

// TestRun_BothTransportsBlocked verifies that when both QUIC and HTTP/2 are
// blocked on all regions it is a hard fail with no suggested protocol.
func TestRun_BothTransportsBlocked(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)

	dns := mocks.NewMockDNSResolver(ctrl)
	tcp := mocks.NewMockTCPDialer(ctrl)
	quicD := mocks.NewMockQUICDialer(ctrl)
	mgmt := mocks.NewMockManagementDialer(ctrl)

	dns.EXPECT().Resolve(gomock.Any(), gomock.Any()).Return(twoRegionAddrs(), nil)
	tcp.EXPECT().DialEdge(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nil, errors.New("blocked")).AnyTimes()
	quicD.EXPECT().DialQuic(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nil, errors.New("blocked")).AnyTimes()
	mgmt.EXPECT().DialContext(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nopConn{}, nil)

	report := Run(t.Context(), emptyCert, Config{Timeout: 2 * time.Second, IPVersion: allregions.Auto},
		features.PostQuantumPrefer, nopLogger(), RunDialers{DNSResolver: dns, TCPDialer: tcp, QUICDialer: quicD, ManagementDialer: mgmt})

	// 2 DNS Pass + 2 QUIC Fail + 2 HTTP2 Fail + 1 API Pass.
	requireStatuses(t, report, Pass, Pass, Fail, Fail, Fail, Fail, Pass)
	assert.Nil(t, report.SuggestedProtocol)
	assert.True(t, report.hasHardFail())
}

// TestRun_PartialRegionQUICFail verifies "worst wins" semantics: when QUIC
// passes for region1 but fails for region2, QUIC is treated as failed and
// HTTP/2 becomes the suggested protocol.
func TestRun_PartialRegionQUICFail(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)

	dns := mocks.NewMockDNSResolver(ctrl)
	tcp := mocks.NewMockTCPDialer(ctrl)
	quicD := mocks.NewMockQUICDialer(ctrl)
	mgmt := mocks.NewMockManagementDialer(ctrl)
	fakeQUICConn := newFakeQUICConn(ctrl)

	// Two regions: 1.2.3.4 (region1) and 5.6.7.8 (region2).
	dns.EXPECT().Resolve(gomock.Any(), gomock.Any()).Return(twoRegionAddrs(), nil)

	// TCP/HTTP2: both regions pass.
	tcp.EXPECT().DialEdge(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nopConn{}, nil).AnyTimes()

	// QUIC: region1 (1.2.3.4) passes, region2 (5.6.7.8) fails.
	region1Addr := &net.UDPAddr{IP: net.ParseIP("1.2.3.4"), Port: 7844}
	region2Addr := &net.UDPAddr{IP: net.ParseIP("5.6.7.8"), Port: 7844}
	quicD.EXPECT().DialQuic(gomock.Any(), gomock.Any(), gomock.Any(), region1Addr.AddrPort(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(fakeQUICConn, nil).AnyTimes()
	quicD.EXPECT().DialQuic(gomock.Any(), gomock.Any(), gomock.Any(), region2Addr.AddrPort(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nil, errors.New("connection refused")).AnyTimes()

	mgmt.EXPECT().DialContext(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nopConn{}, nil)

	report := Run(t.Context(), emptyCert, Config{Timeout: 2 * time.Second, IPVersion: allregions.Auto},
		features.PostQuantumPrefer, nopLogger(), RunDialers{DNSResolver: dns, TCPDialer: tcp, QUICDialer: quicD, ManagementDialer: mgmt})

	// 2 DNS Pass + QUIC-region1 Pass + QUIC-region2 Fail + 2 HTTP2 Pass + 1 API Pass.
	requireStatuses(t, report, Pass, Pass, Pass, Fail, Pass, Pass, Pass)

	// Worst wins: region2 QUIC failed, so QUIC is treated as failed overall.
	// HTTP/2 passes on all regions → HTTP/2 is the suggested protocol.
	require.NotNil(t, report.SuggestedProtocol)
	assert.Equal(t, connection.HTTP2, *report.SuggestedProtocol)
	assert.False(t, report.hasHardFail())
	assert.True(t, report.hasWarn())
}

// TestRun_DNSFail_SkipsTransports verifies that when DNS fails, transport rows
// are emitted as Skip (one per DNS region) and no transport dials are made.
func TestRun_DNSFail_SkipsTransports(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)

	dns := mocks.NewMockDNSResolver(ctrl)
	tcp := mocks.NewMockTCPDialer(ctrl)
	quicD := mocks.NewMockQUICDialer(ctrl)
	mgmt := mocks.NewMockManagementDialer(ctrl)

	dns.EXPECT().Resolve(gomock.Any(), gomock.Any()).
		Return(nil, errors.New("no such host")).AnyTimes()
	// Transport dialers must NOT be called when DNS fails.
	tcp.EXPECT().DialEdge(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
	quicD.EXPECT().DialQuic(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
	mgmt.EXPECT().DialContext(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nopConn{}, nil)

	report := Run(t.Context(), emptyCert, Config{Timeout: 2 * time.Second, IPVersion: allregions.Auto},
		features.PostQuantumPrefer, nopLogger(), RunDialers{DNSResolver: dns, TCPDialer: tcp, QUICDialer: quicD, ManagementDialer: mgmt})

	// DNS failure emits 2 Fail rows (one per default region).
	// Transport rows: one skip per DNS region for QUIC and HTTP/2 = 2 QUIC skips + 2 HTTP2 skips.
	// 2 DNS Fail + 2 QUIC Skip + 2 HTTP2 Skip + 1 API Pass = 7 results.
	require.Len(t, report.Results, 7)
	assert.Equal(t, Fail, report.Results[0].ProbeStatus, "DNS region1")
	assert.Equal(t, Fail, report.Results[1].ProbeStatus, "DNS region2")
	assert.Equal(t, Skip, report.Results[2].ProbeStatus, "QUIC region1 must be skipped")
	assert.Equal(t, Skip, report.Results[3].ProbeStatus, "QUIC region2 must be skipped")
	assert.Equal(t, Skip, report.Results[4].ProbeStatus, "HTTP/2 region1 must be skipped")
	assert.Equal(t, Skip, report.Results[5].ProbeStatus, "HTTP/2 region2 must be skipped")
	assert.Equal(t, Pass, report.Results[6].ProbeStatus, "API still runs")
	assert.True(t, report.hasHardFail())
}

// TestRun_ManagementAPIFail verifies that a Management API failure results
// in a warning (not a hard fail) and QUIC remains the suggested protocol.
func TestRun_ManagementAPIFail(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)

	dns := mocks.NewMockDNSResolver(ctrl)
	tcp := mocks.NewMockTCPDialer(ctrl)
	quicD := mocks.NewMockQUICDialer(ctrl)
	mgmt := mocks.NewMockManagementDialer(ctrl)
	fakeQUICConn := newFakeQUICConn(ctrl)

	dns.EXPECT().Resolve(gomock.Any(), gomock.Any()).Return(twoRegionAddrs(), nil)
	// twoRegionAddrs has 2 regions × 1 V4 address each; each succeeds on first try.
	tcp.EXPECT().DialEdge(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nopConn{}, nil).Times(2)
	quicD.EXPECT().DialQuic(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(fakeQUICConn, nil).Times(2)
	mgmt.EXPECT().DialContext(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nil, errors.New("connection refused")).AnyTimes()

	report := Run(t.Context(), emptyCert, Config{Timeout: 2 * time.Second, IPVersion: allregions.Auto},
		features.PostQuantumPrefer, nopLogger(), RunDialers{DNSResolver: dns, TCPDialer: tcp, QUICDialer: quicD, ManagementDialer: mgmt})

	// 2 DNS Pass + 2 QUIC Pass + 2 HTTP2 Pass + 1 API Fail.
	requireStatuses(t, report, Pass, Pass, Pass, Pass, Pass, Pass, Fail)
	require.NotNil(t, report.SuggestedProtocol)
	assert.Equal(t, connection.QUIC, *report.SuggestedProtocol)
	assert.False(t, report.hasHardFail())
	assert.True(t, report.hasWarn())
}

// TestRun_RegionFlagForwardedToDNS verifies that the --region flag is passed
// verbatim to the DNS resolver and that regional hostnames appear in the results.
func TestRun_RegionFlagForwardedToDNS(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)

	dns := mocks.NewMockDNSResolver(ctrl)
	tcp := mocks.NewMockTCPDialer(ctrl)
	quicD := mocks.NewMockQUICDialer(ctrl)
	mgmt := mocks.NewMockManagementDialer(ctrl)
	fakeQUICConn := newFakeQUICConn(ctrl)

	// The region string must be forwarded verbatim to the DNS resolver.
	dns.EXPECT().Resolve(gomock.Any(), "us").Return(twoRegionAddrs(), nil)
	tcp.EXPECT().DialEdge(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nopConn{}, nil).Times(2)
	quicD.EXPECT().DialQuic(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(fakeQUICConn, nil).Times(2)
	mgmt.EXPECT().DialContext(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nopConn{}, nil)

	report := Run(t.Context(), emptyCert, Config{Region: "us", Timeout: 2 * time.Second, IPVersion: allregions.Auto},
		features.PostQuantumPrefer, nopLogger(), RunDialers{DNSResolver: dns, TCPDialer: tcp, QUICDialer: quicD, ManagementDialer: mgmt})

	// DNS rows carry regional hostnames (indices 0 and 1).
	assert.Equal(t, "us-region1.v2.argotunnel.com", report.Results[0].Target, "DNS region1")
	assert.Equal(t, "us-region2.v2.argotunnel.com", report.Results[1].Target, "DNS region2")

	// Transport rows reuse the same regional hostnames (QUIC: 2,3 / HTTP2: 4,5).
	assert.Equal(t, "us-region1.v2.argotunnel.com", report.Results[2].Target, "QUIC region1")
	assert.Equal(t, "us-region2.v2.argotunnel.com", report.Results[3].Target, "QUIC region2")
	assert.Equal(t, "us-region1.v2.argotunnel.com", report.Results[4].Target, "HTTP2 region1")
	assert.Equal(t, "us-region2.v2.argotunnel.com", report.Results[5].Target, "HTTP2 region2")
}

// TestRun_QUICUsesProbeConnIndex verifies that the QUIC probe always uses the
// reserved sentinel connIndex (math.MaxUint8 = 255) to bypass port-reuse checks.
func TestRun_QUICUsesProbeConnIndex(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)

	dns := mocks.NewMockDNSResolver(ctrl)
	tcp := mocks.NewMockTCPDialer(ctrl)
	quicD := mocks.NewMockQUICDialer(ctrl)
	mgmt := mocks.NewMockManagementDialer(ctrl)
	fakeQUICConn := newFakeQUICConn(ctrl)

	dns.EXPECT().Resolve(gomock.Any(), gomock.Any()).Return(twoRegionAddrs(), nil)
	tcp.EXPECT().DialEdge(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nopConn{}, nil).Times(2)
	// connIndex must be the reserved sentinel (math.MaxUint8 = 255), never 0.
	// twoRegionAddrs has 2 regions × 1 V4 address each → 2 calls.
	quicD.EXPECT().DialQuic(
		gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
		gomock.Eq(uint8(math.MaxUint8)),
		gomock.Any(), gomock.Any(),
	).Return(fakeQUICConn, nil).Times(2)
	mgmt.EXPECT().DialContext(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nopConn{}, nil)

	Run(t.Context(), emptyCert, Config{Timeout: 2 * time.Second, IPVersion: allregions.Auto},
		features.PostQuantumPrefer, nopLogger(), RunDialers{DNSResolver: dns, TCPDialer: tcp, QUICDialer: quicD, ManagementDialer: mgmt})
}

// TestRun_BothFamiliesProbed verifies that when both V4 and V6 addresses are
// present in the DNS response, both are probed (2 regions × 2 families = 4 dials).
func TestRun_BothFamiliesProbed(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)

	dns := mocks.NewMockDNSResolver(ctrl)
	tcp := mocks.NewMockTCPDialer(ctrl)
	quicD := mocks.NewMockQUICDialer(ctrl)
	mgmt := mocks.NewMockManagementDialer(ctrl)
	fakeQUICConn := newFakeQUICConn(ctrl)

	dns.EXPECT().Resolve(gomock.Any(), gomock.Any()).Return(twoRegionAddrsBothFamilies(), nil)
	// 2 regions × 2 families = 4 dial calls each for QUIC and HTTP/2.
	tcp.EXPECT().DialEdge(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nopConn{}, nil).Times(4)
	quicD.EXPECT().DialQuic(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(fakeQUICConn, nil).Times(4)
	mgmt.EXPECT().DialContext(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nopConn{}, nil)

	report := Run(t.Context(), emptyCert, Config{Timeout: 2 * time.Second, IPVersion: allregions.Auto},
		features.PostQuantumPrefer, nopLogger(), RunDialers{DNSResolver: dns, TCPDialer: tcp, QUICDialer: quicD, ManagementDialer: mgmt})

	// 2 DNS + 2 QUIC + 2 HTTP2 + 1 API = 7 results, all passing.
	requireStatuses(t, report, Pass, Pass, Pass, Pass, Pass, Pass, Pass)
	require.NotNil(t, report.SuggestedProtocol)
	assert.Equal(t, connection.QUIC, *report.SuggestedProtocol)
}

// TestRun_IPVersionRestriction verifies that when a single IP family is
// configured, only that family is probed (2 regions × 1 addr = 2 dials per
// transport) and the excluded family is never dialled.
func TestRun_IPVersionRestriction(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		ipVersion allregions.ConfigIPVersion
	}{
		{"IPv4Only skips V6", allregions.IPv4Only},
		{"IPv6Only skips V4", allregions.IPv6Only},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctrl := gomock.NewController(t)

			dns := mocks.NewMockDNSResolver(ctrl)
			tcp := mocks.NewMockTCPDialer(ctrl)
			quicD := mocks.NewMockQUICDialer(ctrl)
			mgmt := mocks.NewMockManagementDialer(ctrl)
			fakeQUICConn := newFakeQUICConn(ctrl)

			dns.EXPECT().Resolve(gomock.Any(), gomock.Any()).Return(twoRegionAddrsBothFamilies(), nil)
			// 2 regions × 1 addr per restricted family = 2 dials each.
			tcp.EXPECT().DialEdge(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(nopConn{}, nil).Times(2)
			quicD.EXPECT().DialQuic(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(fakeQUICConn, nil).Times(2)
			mgmt.EXPECT().DialContext(gomock.Any(), gomock.Any(), gomock.Any()).
				Return(nopConn{}, nil)

			report := Run(t.Context(), emptyCert, Config{Timeout: 2 * time.Second, IPVersion: tt.ipVersion},
				features.PostQuantumPrefer, nopLogger(), RunDialers{DNSResolver: dns, TCPDialer: tcp, QUICDialer: quicD, ManagementDialer: mgmt})

			requireStatuses(t, report, Pass, Pass, Pass, Pass, Pass, Pass, Pass)
		})
	}
}

// TestRun_HangingIPv6DoesNotFailOtherRegions verifies that, with automatic IP
// selection on a host without a working IPv6 route, slow IPv6 probes against
// one region do not use up the suite deadline and make another region's
// reachable IPv4 address be reported as failed.
func TestRun_HangingIPv6DoesNotFailOtherRegions(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)

	dns := mocks.NewMockDNSResolver(ctrl)
	tcp := mocks.NewMockTCPDialer(ctrl)
	quicD := mocks.NewMockQUICDialer(ctrl)
	mgmt := mocks.NewMockManagementDialer(ctrl)
	fakeQUICConn := newFakeQUICConn(ctrl)

	dns.EXPECT().Resolve(gomock.Any(), gomock.Any()).Return(twoRegionAddrsBothFamilies(), nil)

	// IPv4 dials succeed; IPv6 dials hang until their context is done.
	tcp.EXPECT().DialEdge(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, _ time.Duration, _ *tls.Config, addr *net.TCPAddr, _ net.IP) (net.Conn, error) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if addr.IP.To4() == nil {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return nopConn{}, nil
		}).AnyTimes()
	quicD.EXPECT().DialQuic(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, _ *quic.Config, _ *tls.Config, addr netip.AddrPort, _ net.IP, _ uint8, _ *zerolog.Logger, _ dialopts.DialOpts) (cfdquic.QUICConnection, error) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if !addr.Addr().Unmap().Is4() {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return fakeQUICConn, nil
		}).AnyTimes()
	mgmt.EXPECT().DialContext(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nopConn{}, nil)

	report := Run(t.Context(), emptyCert, Config{Timeout: time.Second, IPVersion: allregions.Auto},
		features.PostQuantumPrefer, nopLogger(), RunDialers{DNSResolver: dns, TCPDialer: tcp, QUICDialer: quicD, ManagementDialer: mgmt})

	// 2 DNS + 2 QUIC + 2 HTTP2 + 1 API: every region is reachable over IPv4.
	requireStatuses(t, report, Pass, Pass, Pass, Pass, Pass, Pass, Pass)
}

// TestRun_HangingIPv4DoesNotFailWorkingIPv6 is the mirror of
// TestRun_HangingIPv6DoesNotFailOtherRegions: with automatic IP selection on a
// host where IPv4 packets are silently dropped but IPv6 works, the slow IPv4
// probes inside a region must not use up the suite deadline before that
// region's reachable IPv6 address has been tried.
func TestRun_HangingIPv4DoesNotFailWorkingIPv6(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)

	dns := mocks.NewMockDNSResolver(ctrl)
	tcp := mocks.NewMockTCPDialer(ctrl)
	quicD := mocks.NewMockQUICDialer(ctrl)
	mgmt := mocks.NewMockManagementDialer(ctrl)
	fakeQUICConn := newFakeQUICConn(ctrl)

	dns.EXPECT().Resolve(gomock.Any(), gomock.Any()).Return(twoRegionAddrsBothFamilies(), nil)

	// IPv6 dials succeed; IPv4 dials hang until their context is done.
	tcp.EXPECT().DialEdge(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, _ time.Duration, _ *tls.Config, addr *net.TCPAddr, _ net.IP) (net.Conn, error) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if addr.IP.To4() != nil {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return nopConn{}, nil
		}).AnyTimes()
	quicD.EXPECT().DialQuic(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, _ *quic.Config, _ *tls.Config, addr netip.AddrPort, _ net.IP, _ uint8, _ *zerolog.Logger, _ dialopts.DialOpts) (cfdquic.QUICConnection, error) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if addr.Addr().Unmap().Is4() {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return fakeQUICConn, nil
		}).AnyTimes()
	mgmt.EXPECT().DialContext(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nopConn{}, nil)

	report := Run(t.Context(), emptyCert, Config{Timeout: time.Second, IPVersion: allregions.Auto},
		features.PostQuantumPrefer, nopLogger(), RunDialers{DNSResolver: dns, TCPDialer: tcp, QUICDialer: quicD, ManagementDialer: mgmt})

	// 2 DNS + 2 QUIC + 2 HTTP2 + 1 API: every region is reachable over IPv6.
	requireStatuses(t, report, Pass, Pass, Pass, Pass, Pass, Pass, Pass)
}

// TestRun_EdgeAddrs_SingleAddr verifies that a single --edge addr bypasses DNS
// probing. The report contains one DNS Skip row, transport rows labeled with
// the raw addr string, and the Management API row.
func TestRun_EdgeAddrs_CancellationKeepsUntriedTargets(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		attempted []string
	}{
		{name: "canceled before discovery"},
		{name: "canceled after a successful lookup", attempted: []string{"127.0.0.1:7844", "invalid-address"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			// Cancel when the invalid address is reported, after the first lookup succeeds.
			log := zerolog.New(io.Discard).Hook(zerolog.HookFunc(func(_ *zerolog.Event, level zerolog.Level, _ string) {
				if level == zerolog.ErrorLevel {
					cancel()
				}
			}))
			ctrl := gomock.NewController(t)
			tcp := mocks.NewMockTCPDialer(ctrl)
			quic := mocks.NewMockQUICDialer(ctrl)
			mgmt := mocks.NewMockManagementDialer(ctrl)
			mgmt.EXPECT().DialContext(gomock.Any(), "tcp", targetAPI).Return(nil, context.Canceled)
			if len(tc.attempted) == 0 {
				cancel()
			} else {
				tcp.EXPECT().DialEdge(gomock.Any(), gomock.Any(), gomock.Any(), &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 7844}, gomock.Any()).Return(nil, context.Canceled)
				quic.EXPECT().DialQuic(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, context.Canceled)
			}
			untried := []string{"127.0.0.2:7844", "127.0.0.3:7844"}
			addrs := append(tc.attempted, untried...)
			report := Run(ctx, emptyCert, Config{EdgeAddrs: addrs, IPVersion: allregions.Auto}, features.PostQuantumPrefer, &log,
				RunDialers{TCPDialer: tcp, QUICDialer: quic, ManagementDialer: mgmt})
			require.Len(t, report.Results, 3*len(addrs)+1)
			for _, target := range untried {
				var types []ProbeType
				for _, row := range report.Results {
					if row.Target == target {
						types = append(types, row.Type)
						assert.Equal(t, Skip, row.ProbeStatus)
						assert.Equal(t, context.Canceled.Error(), row.Details)
					}
				}
				assert.ElementsMatch(t, []ProbeType{ProbeTypeDNS, ProbeTypeQUIC, ProbeTypeHTTP2}, types)
			}
		})
	}
}

func TestRun_EdgeAddrs_SingleAddr(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)

	tcp := mocks.NewMockTCPDialer(ctrl)
	quicD := mocks.NewMockQUICDialer(ctrl)
	mgmt := mocks.NewMockManagementDialer(ctrl)
	fakeQUICConn := newFakeQUICConn(ctrl)

	// DNS resolver must NOT be called when EdgeAddrs is set.
	dns := mocks.NewMockDNSResolver(ctrl)
	dns.EXPECT().Resolve(gomock.Any(), gomock.Any()).Times(0)

	// One addr resolves to one group → one dial per transport.
	tcp.EXPECT().DialEdge(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nopConn{}, nil).Times(1)
	quicD.EXPECT().DialQuic(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(fakeQUICConn, nil).Times(1)
	mgmt.EXPECT().DialContext(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nopConn{}, nil)

	cfg := Config{
		EdgeAddrs: []string{"127.0.0.1:7844"},
		Timeout:   2 * time.Second,
		IPVersion: allregions.Auto,
	}
	report := Run(t.Context(), emptyCert, cfg, features.PostQuantumPrefer, nopLogger(),
		RunDialers{DNSResolver: dns, TCPDialer: tcp, QUICDialer: quicD, ManagementDialer: mgmt})

	// 1 DNS Skip + 1 QUIC + 1 HTTP2 + 1 API = 4 results.
	requireStatuses(t, report, Pass, Pass, Pass, Pass)
	assert.Equal(t, ProbeTypeDNS, report.Results[0].Type, "first row must be DNS skip")
	assert.Equal(t, "127.0.0.1:7844", report.Results[1].Target, "QUIC target must be the raw --edge addr")
	assert.Equal(t, "127.0.0.1:7844", report.Results[2].Target, "HTTP2 target must be the raw --edge addr")
	require.NotNil(t, report.SuggestedProtocol)
	assert.Equal(t, connection.QUIC, *report.SuggestedProtocol)
}

// TestRun_EdgeAddrs_MultipleAddrs verifies that multiple --edge addrs produce
// one transport row per addr, each labeled with its original addr string.
func TestRun_EdgeAddrs_MultipleAddrs(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)

	tcp := mocks.NewMockTCPDialer(ctrl)
	quicD := mocks.NewMockQUICDialer(ctrl)
	mgmt := mocks.NewMockManagementDialer(ctrl)
	fakeQUICConn := newFakeQUICConn(ctrl)

	dns := mocks.NewMockDNSResolver(ctrl)
	dns.EXPECT().Resolve(gomock.Any(), gomock.Any()).Times(0)

	// Two addrs → two groups → two dials per transport.
	tcp.EXPECT().DialEdge(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nopConn{}, nil).Times(2)
	quicD.EXPECT().DialQuic(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(fakeQUICConn, nil).Times(2)
	mgmt.EXPECT().DialContext(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nopConn{}, nil)

	cfg := Config{
		EdgeAddrs: []string{"127.0.0.1:7844", "127.0.0.2:7844"},
		Timeout:   2 * time.Second,
		IPVersion: allregions.Auto,
	}
	report := Run(t.Context(), emptyCert, cfg, features.PostQuantumPrefer, nopLogger(),
		RunDialers{DNSResolver: dns, TCPDialer: tcp, QUICDialer: quicD, ManagementDialer: mgmt})

	// 2 DNS Pass (one per addr) + 2 QUIC + 2 HTTP2 + 1 API = 7 results.
	requireStatuses(t, report, Pass, Pass, Pass, Pass, Pass, Pass, Pass)
	assert.Equal(t, ProbeTypeDNS, report.Results[0].Type, "first row must be DNS skip addr1")
	assert.Equal(t, "127.0.0.1:7844", report.Results[0].Target, "DNS skip addr1 label")
	assert.Equal(t, ProbeTypeDNS, report.Results[1].Type, "second row must be DNS skip addr2")
	assert.Equal(t, "127.0.0.2:7844", report.Results[1].Target, "DNS skip addr2 label")
	assert.Equal(t, "127.0.0.1:7844", report.Results[2].Target, "QUIC addr1")
	assert.Equal(t, "127.0.0.2:7844", report.Results[3].Target, "QUIC addr2")
	assert.Equal(t, "127.0.0.1:7844", report.Results[4].Target, "HTTP2 addr1")
	assert.Equal(t, "127.0.0.2:7844", report.Results[5].Target, "HTTP2 addr2")
}

// TestRun_EdgeAddrs_UnresolvableAddr verifies that when all --edge addrs fail
// to resolve, the DNS resolver is not called and transport rows are skipped,
// mirroring the DNS skip row.
func TestRun_EdgeAddrs_UnresolvableAddr(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)

	tcp := mocks.NewMockTCPDialer(ctrl)
	quicD := mocks.NewMockQUICDialer(ctrl)
	mgmt := mocks.NewMockManagementDialer(ctrl)

	dns := mocks.NewMockDNSResolver(ctrl)
	dns.EXPECT().Resolve(gomock.Any(), gomock.Any()).Times(0)

	// Unresolvable addr → no groups → no transport dials.
	tcp.EXPECT().DialEdge(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
	quicD.EXPECT().DialQuic(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
	mgmt.EXPECT().DialContext(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nopConn{}, nil)

	cfg := Config{
		EdgeAddrs: []string{"not-a-valid-addr"},
		Timeout:   2 * time.Second,
		IPVersion: allregions.Auto,
	}
	report := Run(t.Context(), emptyCert, cfg, features.PostQuantumPrefer, nopLogger(),
		RunDialers{DNSResolver: dns, TCPDialer: tcp, QUICDialer: quicD, ManagementDialer: mgmt})

	// 1 DNS Fail + 1 QUIC Skip + 1 HTTP2 Skip + 1 API = 4 results.
	requireStatuses(t, report, Fail, Skip, Skip, Pass)
	assert.Equal(t, ProbeTypeDNS, report.Results[0].Type)
	assert.Equal(t, "not-a-valid-addr", report.Results[0].Target)
	assert.Equal(t, ProbeTypeQUIC, report.Results[1].Type)
	assert.Equal(t, ProbeTypeHTTP2, report.Results[2].Type)
	assert.Nil(t, report.SuggestedProtocol)
	assert.True(t, report.hasHardFail())
}

// ---------------------------------------------------------------------------
// Protocol override tests
// ---------------------------------------------------------------------------

// TestRun_ProtocolOverride_HTTP2_BothPass verifies that when --protocol http2
// is set and both transports are reachable, the summary reports HTTP/2 (not
// QUIC, which would otherwise win the heuristic).
func TestRun_ProtocolOverride_HTTP2_BothPass(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)

	dns := mocks.NewMockDNSResolver(ctrl)
	tcp := mocks.NewMockTCPDialer(ctrl)
	quicD := mocks.NewMockQUICDialer(ctrl)
	mgmt := mocks.NewMockManagementDialer(ctrl)
	fakeQUICConn := newFakeQUICConn(ctrl)

	dns.EXPECT().Resolve(gomock.Any(), gomock.Any()).Return(twoRegionAddrs(), nil)
	tcp.EXPECT().DialEdge(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nopConn{}, nil).AnyTimes()
	quicD.EXPECT().DialQuic(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(fakeQUICConn, nil).AnyTimes()
	mgmt.EXPECT().DialContext(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nopConn{}, nil)

	cfg := Config{
		Timeout:          2 * time.Second,
		IPVersion:        allregions.Auto,
		ProtocolOverride: "http2",
	}
	report := Run(t.Context(), emptyCert, cfg, features.PostQuantumPrefer, nopLogger(),
		RunDialers{DNSResolver: dns, TCPDialer: tcp, QUICDialer: quicD, ManagementDialer: mgmt})

	// Both transports pass, but the override must win — HTTP/2 is reported.
	require.NotNil(t, report.SuggestedProtocol)
	assert.Equal(t, connection.HTTP2, *report.SuggestedProtocol,
		"override http2 should be reported even though QUIC probes also passed")
	assert.False(t, report.hasHardFail())
}

// TestRun_ProtocolOverride_QUIC_BothPass verifies that when --protocol quic is
// set and both transports are reachable, the summary reports QUIC (same as the
// heuristic would choose, but driven by the override).
func TestRun_ProtocolOverride_QUIC_BothPass(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)

	dns := mocks.NewMockDNSResolver(ctrl)
	tcp := mocks.NewMockTCPDialer(ctrl)
	quicD := mocks.NewMockQUICDialer(ctrl)
	mgmt := mocks.NewMockManagementDialer(ctrl)
	fakeQUICConn := newFakeQUICConn(ctrl)

	dns.EXPECT().Resolve(gomock.Any(), gomock.Any()).Return(twoRegionAddrs(), nil)
	tcp.EXPECT().DialEdge(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nopConn{}, nil).AnyTimes()
	quicD.EXPECT().DialQuic(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(fakeQUICConn, nil).AnyTimes()
	mgmt.EXPECT().DialContext(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nopConn{}, nil)

	cfg := Config{
		Timeout:          2 * time.Second,
		IPVersion:        allregions.Auto,
		ProtocolOverride: "quic",
	}
	report := Run(t.Context(), emptyCert, cfg, features.PostQuantumPrefer, nopLogger(),
		RunDialers{DNSResolver: dns, TCPDialer: tcp, QUICDialer: quicD, ManagementDialer: mgmt})

	require.NotNil(t, report.SuggestedProtocol)
	assert.Equal(t, connection.QUIC, *report.SuggestedProtocol)
	assert.False(t, report.hasHardFail())
}

// TestRun_ProtocolOverride_HTTP2_QUICBlocked verifies that when --protocol http2
// is set and QUIC is blocked, we still report HTTP/2 (not a fallback to the
// heuristic, since the overridden transport is healthy).
func TestRun_ProtocolOverride_HTTP2_QUICBlocked(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)

	dns := mocks.NewMockDNSResolver(ctrl)
	tcp := mocks.NewMockTCPDialer(ctrl)
	quicD := mocks.NewMockQUICDialer(ctrl)
	mgmt := mocks.NewMockManagementDialer(ctrl)

	dns.EXPECT().Resolve(gomock.Any(), gomock.Any()).Return(twoRegionAddrs(), nil)
	tcp.EXPECT().DialEdge(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nopConn{}, nil).AnyTimes()
	quicD.EXPECT().DialQuic(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nil, errors.New("blocked")).AnyTimes()
	mgmt.EXPECT().DialContext(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nopConn{}, nil)

	cfg := Config{
		Timeout:          2 * time.Second,
		IPVersion:        allregions.Auto,
		ProtocolOverride: "http2",
	}
	report := Run(t.Context(), emptyCert, cfg, features.PostQuantumPrefer, nopLogger(),
		RunDialers{DNSResolver: dns, TCPDialer: tcp, QUICDialer: quicD, ManagementDialer: mgmt})

	require.NotNil(t, report.SuggestedProtocol)
	assert.Equal(t, connection.HTTP2, *report.SuggestedProtocol)
	assert.False(t, report.hasHardFail())
}

// TestRun_ProtocolOverride_HTTP2_BothBlocked verifies that when --protocol http2
// is set but the HTTP/2 transport itself also fails (hard fail), the override
// falls through to the heuristic which returns nil — there is no usable protocol.
func TestRun_ProtocolOverride_HTTP2_BothBlocked(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)

	dns := mocks.NewMockDNSResolver(ctrl)
	tcp := mocks.NewMockTCPDialer(ctrl)
	quicD := mocks.NewMockQUICDialer(ctrl)
	mgmt := mocks.NewMockManagementDialer(ctrl)

	dns.EXPECT().Resolve(gomock.Any(), gomock.Any()).Return(twoRegionAddrs(), nil)
	tcp.EXPECT().DialEdge(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nil, errors.New("blocked")).AnyTimes()
	quicD.EXPECT().DialQuic(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nil, errors.New("blocked")).AnyTimes()
	mgmt.EXPECT().DialContext(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nopConn{}, nil)

	cfg := Config{
		Timeout:          2 * time.Second,
		IPVersion:        allregions.Auto,
		ProtocolOverride: "http2",
	}
	report := Run(t.Context(), emptyCert, cfg, features.PostQuantumPrefer, nopLogger(),
		RunDialers{DNSResolver: dns, TCPDialer: tcp, QUICDialer: quicD, ManagementDialer: mgmt})

	// The overridden transport (HTTP/2) is blocked, so the override cannot be
	// honoured and the hard-fail path reports no suggested protocol.
	assert.Nil(t, report.SuggestedProtocol)
	assert.True(t, report.hasHardFail())
}
