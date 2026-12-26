package edgediscovery

import (
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cfdcrypto "github.com/cloudflare/cloudflared/crypto"
	"github.com/cloudflare/cloudflared/features"
	"github.com/cloudflare/cloudflared/tlsconfig"
)

func TestDialEdgeEnforcesTLS13(t *testing.T) {
	t.Parallel()

	const timeout = 5 * time.Second
	for _, pq := range []struct {
		name string
		mode features.PostQuantumMode
	}{
		{"prefer", features.PostQuantumPrefer},
		{"strict", features.PostQuantumStrict},
	} {
		for _, version := range []uint16{tls.VersionTLS13, tls.VersionTLS12} {
			t.Run(pq.name+"/"+tls.VersionName(version), func(t *testing.T) {
				t.Parallel()

				peer := httptest.NewUnstartedServer(nil)
				// ReadHeaderTimeout also bounds the server's TLS handshake.
				peer.Config.ReadHeaderTimeout = timeout
				peer.TLS = &tls.Config{ //nolint:gosec // Intentionally tests TLS 1.2 peer rejection.
					MinVersion: version,
					MaxVersion: version,
				}
				peer.StartTLS()
				t.Cleanup(peer.Close)

				addr, ok := peer.Listener.Addr().(*net.TCPAddr)
				require.True(t, ok)
				base, err := tlsconfig.CreateTunnelConfig("", addr.IP.String())
				require.NoError(t, err)
				base.RootCAs = x509.NewCertPool()
				base.RootCAs.AddCert(peer.Certificate())
				clientTLS, err := cfdcrypto.TLSConfigWithCurvePreferences(base, pq.mode)
				require.NoError(t, err)
				assert.Equal(t, uint16(tls.VersionTLS13), clientTLS.MinVersion)

				conn, err := DialEdge(t.Context(), timeout, clientTLS, addr, nil)
				if conn != nil {
					defer func() { _ = conn.Close() }()
				}
				if version == tls.VersionTLS12 {
					var dialErr DialError
					require.ErrorAs(t, err, &dialErr)
					require.ErrorContains(t, err, "TLS handshake with edge error")
					return
				}
				require.NoError(t, err)
				tlsConn, ok := conn.(*tls.Conn)
				require.True(t, ok)
				assert.Equal(t, version, tlsConn.ConnectionState().Version)
			})
		}
	}
}
