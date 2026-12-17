package crypto

import (
	"crypto/tls"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/cloudflare/cloudflared/features"
)

// TestCurvePreferences verifies that getCurvePreferences returns the
// documented curve list for each supported PostQuantumMode. The expected
// values correspond to the contract described in the package documentation
// and must be identical under FIPS and non-FIPS builds (see TUN-10413).
func TestCurvePreferences(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		expectedCurves []tls.CurveID
		pqMode         features.PostQuantumMode
	}{
		{
			name:           "Prefer PQ",
			pqMode:         features.PostQuantumPrefer,
			expectedCurves: []tls.CurveID{tls.X25519MLKEM768, tls.CurveP256},
		},
		{
			name:           "Strict PQ",
			pqMode:         features.PostQuantumStrict,
			expectedCurves: []tls.CurveID{tls.X25519MLKEM768},
		},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			t.Parallel()
			curves, err := getCurvePreferences(tcase.pqMode)
			require.NoError(t, err)
			require.Equal(t, tcase.expectedCurves, curves)
		})
	}
}

// TestTLSConfigWithCurvePreferences verifies that TLSConfigWithCurvePreferences
// clones the provided tls.Config without mutating it, applies the documented
// curve list for each supported mode, and rejects unknown modes.
func TestTLSConfigWithCurvePreferences(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		pqMode         features.PostQuantumMode
		expectedCurves []tls.CurveID
	}{
		{
			name:           "Prefer PQ",
			pqMode:         features.PostQuantumPrefer,
			expectedCurves: []tls.CurveID{tls.X25519MLKEM768, tls.CurveP256},
		},
		{
			name:           "Strict PQ",
			pqMode:         features.PostQuantumStrict,
			expectedCurves: []tls.CurveID{tls.X25519MLKEM768},
		},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			t.Parallel()

			base := &tls.Config{
				MinVersion: tls.VersionTLS13,
				ServerName: "quic.cftunnel.com",
				NextProtos: []string{"argotunnel"},
			}

			got, err := TLSConfigWithCurvePreferences(base, tcase.pqMode)
			require.NoError(t, err)
			require.NotSame(t, base, got)
			require.Empty(t, base.CurvePreferences, "base tls.Config must not be mutated")
			require.Equal(t, base.ServerName, got.ServerName)
			require.Equal(t, base.NextProtos, got.NextProtos)
			require.Equal(t, tcase.expectedCurves, got.CurvePreferences)
		})
	}

	t.Run("Unknown mode", func(t *testing.T) {
		t.Parallel()

		base := &tls.Config{MinVersion: tls.VersionTLS13}
		got, err := TLSConfigWithCurvePreferences(base, features.PostQuantumMode(255))
		require.Error(t, err)
		require.Nil(t, got)
		require.Empty(t, base.CurvePreferences)
	})
}

// TestCurvePreferenceUnknownMode asserts that passing a PostQuantumMode
// value outside of the documented constants produces an error instead of
// silently returning a nil or default curve list. This protects callers
// from accidentally negotiating with an unintended curve set.
func TestCurvePreferenceUnknownMode(t *testing.T) {
	t.Parallel()

	_, err := getCurvePreferences(features.PostQuantumMode(255))
	require.Error(t, err)
}

// TestReturnedSliceIsIndependent ensures getCurvePreferences returns a
// fresh slice on every call, so that callers cannot corrupt the
// package-level defaults by mutating the result.
func TestReturnedSliceIsIndependent(t *testing.T) {
	t.Parallel()

	first, err := getCurvePreferences(features.PostQuantumPrefer)
	require.NoError(t, err)
	// Mutate the returned slice.
	first[0] = tls.CurveP521

	second, err := getCurvePreferences(features.PostQuantumPrefer)
	require.NoError(t, err)
	require.Equal(t, tls.X25519MLKEM768, second[0], "package defaults must not be affected by caller mutation")
}

// runClientServerHandshake drives a TLS 1.3 handshake using
// TLSConfigWithCurvePreferences for the given pqMode against a local server
// with the optional serverCurves and captures the SupportedCurves list
// advertised by the client in its ClientHello along with the negotiated curve.
func runClientServerHandshake(t *testing.T, pqMode features.PostQuantumMode, serverCurves []tls.CurveID) ([]tls.CurveID, tls.CurveID, error) {
	t.Helper()

	var (
		mu               sync.Mutex
		advertisedCurves []tls.CurveID
	)
	ts := httptest.NewUnstartedServer(nil)
	ts.Config.ErrorLog = log.New(io.Discard, "", 0)
	ts.TLS = &tls.Config{
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: serverCurves,
		GetConfigForClient: func(chi *tls.ClientHelloInfo) (*tls.Config, error) {
			mu.Lock()
			advertisedCurves = slices.Clone(chi.SupportedCurves)
			mu.Unlock()
			return nil, nil
		},
	}
	ts.StartTLS()
	defer ts.Close()

	client := ts.Client()
	transport, ok := client.Transport.(*http.Transport)
	require.True(t, ok)

	tlsConfig, err := TLSConfigWithCurvePreferences(transport.TLSClientConfig, pqMode)
	require.NoError(t, err)
	transport.TLSClientConfig = tlsConfig

	resp, err := client.Head(ts.URL)
	mu.Lock()
	gotCurves := advertisedCurves
	mu.Unlock()
	if err != nil {
		return gotCurves, 0, err
	}
	defer func() { _ = resp.Body.Close() }()

	require.NotNil(t, resp.TLS)
	return gotCurves, resp.TLS.CurveID, nil
}

// TestSupportedCurvesNegotiation verifies that the curves configured by
// TLSConfigWithCurvePreferences survive a real TLS handshake unchanged across
// both PostQuantumPrefer and PostQuantumStrict modes, and that classical
// fallback only occurs under PostQuantumPrefer.
func TestSupportedCurvesNegotiation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name               string
		pqMode             features.PostQuantumMode
		serverCurves       []tls.CurveID
		expectedAdvertised []tls.CurveID
		expectedNegotiated tls.CurveID
		wantErr            bool
	}{
		{
			name:               "Prefer PQ against PQ server",
			pqMode:             features.PostQuantumPrefer,
			expectedAdvertised: []tls.CurveID{tls.X25519MLKEM768, tls.CurveP256},
			expectedNegotiated: tls.X25519MLKEM768,
		},
		{
			name:               "Strict PQ against PQ server",
			pqMode:             features.PostQuantumStrict,
			expectedAdvertised: []tls.CurveID{tls.X25519MLKEM768},
			expectedNegotiated: tls.X25519MLKEM768,
		},
		{
			name:               "Prefer PQ falls back against classical server",
			pqMode:             features.PostQuantumPrefer,
			serverCurves:       []tls.CurveID{tls.CurveP256},
			expectedAdvertised: []tls.CurveID{tls.X25519MLKEM768, tls.CurveP256},
			expectedNegotiated: tls.CurveP256,
		},
		{
			name:               "Strict PQ fails against classical server",
			pqMode:             features.PostQuantumStrict,
			serverCurves:       []tls.CurveID{tls.CurveP256},
			expectedAdvertised: []tls.CurveID{tls.X25519MLKEM768},
			wantErr:            true,
		},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			t.Parallel()

			advertised, negotiated, err := runClientServerHandshake(t, tcase.pqMode, tcase.serverCurves)
			require.Equal(t, tcase.expectedAdvertised, advertised)
			if tcase.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tcase.expectedNegotiated, negotiated)
		})
	}
}
