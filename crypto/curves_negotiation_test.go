package crypto

// Tests in this file assert the curve that a handshake actually
// negotiates, rather than only the curves the client advertises in its
// ClientHello (which is what TestSupportedCurvesNegotiation in
// curves_test.go pins down). They also cover PostQuantumStrict
// end-to-end: the existing test skips Strict on the assumption that
// httptest servers cannot terminate X25519MLKEM768, but crypto/tls has
// implemented X25519MLKEM768 on both sides since Go 1.24, httptest's
// TLS stack is crypto/tls, and this module pins Go 1.27.4 — so a stock
// httptest server negotiates the hybrid group with no extra setup.

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/cloudflare/cloudflared/features"
)

// runNegotiatedHandshake drives a real TLS handshake between a client
// using the curve preferences for pqMode and an httptest server whose own
// CurvePreferences are serverCurves (nil means "standard library
// defaults"). It returns the curve that was actually negotiated, taken
// from the client-side ConnectionState, and any handshake error.
func runNegotiatedHandshake(t *testing.T, pqMode features.PostQuantumMode, serverCurves []tls.CurveID) (tls.CurveID, error) {
	t.Helper()

	ts := httptest.NewUnstartedServer(nil)
	if serverCurves != nil {
		ts.TLS = &tls.Config{ // nolint: gosec
			CurvePreferences: serverCurves,
		}
	}
	ts.StartTLS()
	defer ts.Close()

	clientTLSConfig := ts.Client().Transport.(*http.Transport).TLSClientConfig
	config, err := TLSConfigWithCurvePreferences(clientTLSConfig, pqMode)
	require.NoError(t, err)
	ts.Client().Transport.(*http.Transport).TLSClientConfig = config

	resp, err := ts.Client().Head(ts.URL)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	require.NotNil(t, resp.TLS, "expected a TLS connection state")
	return resp.TLS.CurveID, nil
}

// TestNegotiatedCurveIsMLKEM768 asserts the negotiated — not merely
// advertised — curve for both post-quantum modes against a stock
// httptest server. This is the assertion TestSupportedCurvesNegotiation
// stops one step short of, and it covers PostQuantumStrict end-to-end.
func TestNegotiatedCurveIsMLKEM768(t *testing.T) {
	t.Parallel()

	for _, pqMode := range []features.PostQuantumMode{features.PostQuantumPrefer, features.PostQuantumStrict} {
		negotiated, err := runNegotiatedHandshake(t, pqMode, nil)
		require.NoError(t, err)
		require.Equal(t, tls.X25519MLKEM768, negotiated,
			"mode %v must negotiate X25519MLKEM768 with a PQ-capable server", pqMode)
	}
}

// TestStrictHasNoClassicalFallback asserts that a Strict client refuses
// to shake hands with a server that only offers classical curves: there
// must be no silent downgrade to CurveP256.
func TestStrictHasNoClassicalFallback(t *testing.T) {
	t.Parallel()

	_, err := runNegotiatedHandshake(t, features.PostQuantumStrict, []tls.CurveID{tls.CurveP256})
	require.Error(t, err, "Strict mode must not fall back to a classical-only server")
}

// TestPreferFallsBackToClassical asserts the counterpart for Prefer: a
// classical-only server still negotiates CurveP256, so the fallback the
// mode promises is real and not just an advertised list.
func TestPreferFallsBackToClassical(t *testing.T) {
	t.Parallel()

	negotiated, err := runNegotiatedHandshake(t, features.PostQuantumPrefer, []tls.CurveID{tls.CurveP256})
	require.NoError(t, err)
	require.Equal(t, tls.CurveP256, negotiated)
}
