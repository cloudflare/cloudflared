package bootstrap

import (
	"context"
	"crypto/mldsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/cloudflare/cloudflared/credentials"
)

func TestFetchRootCAs(t *testing.T) {
	t.Parallel()
	first := testCertificatePEM(t, 1, true)
	second := testCertificatePEM(t, 2, true)
	log := zerolog.Nop()
	for _, tc := range []struct{ endpoint, host string }{
		{"", "api.cftunnel.com"},
		{credentials.FedEndpoint, "api.fed.cftunnel.com"},
	} {
		t.Run(tc.host, func(t *testing.T) {
			t.Parallel()
			c := NewClient(tc.endpoint, 1, &log)
			c.httpClient.Transport = bootstrapRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
				assert.Equal(t, http.MethodGet, req.Method)
				assert.Equal(t, "https://"+tc.host+"/v1/root-ca", req.URL.String())
				assert.Empty(t, req.Header.Get("Authorization"))
				return bootstrapTestResponse(http.StatusOK, first+"\n"+strings.ReplaceAll(second, "\n", "\r\n")+" \t\r\n"), nil
			})
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			certs, err := c.FetchRootCAs(ctx)
			require.NoError(t, err)
			require.Len(t, certs, 2)
			assert.Equal(t, int64(1), certs[0].SerialNumber.Int64())
			assert.Equal(t, int64(2), certs[1].SerialNumber.Int64())
			assert.Equal(t, x509.MLDSA, certs[0].PublicKeyAlgorithm)
		})
	}
}

func TestFetchRootCAsRejectsInvalidBundle(t *testing.T) {
	t.Parallel()
	ca := testCertificatePEM(t, 1, true)
	leaf := testCertificatePEM(t, 2, false)
	for _, tc := range []struct{ name, body, wantError string }{
		{"empty", "", "contains no certificates"},
		{"non-CA", ca + leaf, "non-CA certificate"},
		{"malformed PEM", ca + "-----BEGIN CERTIFICATE-----\ninvalid\n", "invalid PEM certificate"},
		{"trailing junk", ca + "unexpected", "invalid PEM certificate"},
		{"wrong PEM type", ca + string(pem.EncodeToMemory(&pem.Block{Type: "OTHER", Bytes: []byte("unexpected")})), "invalid PEM certificate"},
		{"oversize", strings.Repeat(" ", responseLimit) + ca, "exceeds size limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := newTestClient()
			c.httpClient.Transport = bootstrapRoundTripperFunc(func(*http.Request) (*http.Response, error) {
				return bootstrapTestResponse(http.StatusOK, tc.body), nil
			})
			certs, err := c.fetchRootCAs(t.Context())
			require.ErrorContains(t, err, tc.wantError)
			require.Empty(t, certs)
		})
	}
}

func TestFetchRootCAsRetriesUntilValid(t *testing.T) {
	// This test measures deltas on process-wide counters.
	outcomes := []string{outcomeHTTP5xx, outcomeInvalidResponse, outcomeSuccess}
	rootBefore, metadataBefore := make(map[string]float64), make(map[string]float64)
	for _, outcome := range outcomes {
		rootBefore[outcome] = attemptCount(t, operationRootCA, outcome)
		metadataBefore[outcome] = attemptCount(t, operationMetadata, outcome)
	}
	// The fetch is synchronous; synctest advances the retry timers without real sleeps.
	synctest.Test(t, func(t *testing.T) {
		c := newTestClient()
		var requests int
		c.httpClient.Transport = bootstrapRoundTripperFunc(func(*http.Request) (*http.Response, error) {
			requests++
			switch requests {
			case 1:
				return bootstrapTestResponse(http.StatusServiceUnavailable, ""), nil
			case 2:
				return bootstrapTestResponse(http.StatusOK, "not a certificate"), nil
			default:
				return bootstrapTestResponse(http.StatusOK, testCertificatePEM(t, 1, true)), nil
			}
		})
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		certs, err := c.FetchRootCAs(ctx)
		require.NoError(t, err)
		require.Len(t, certs, 1)
		require.Equal(t, 3, requests)
	})
	for _, outcome := range outcomes {
		require.InDelta(t, rootBefore[outcome]+1, attemptCount(t, operationRootCA, outcome), 0.01, "root CA attempts with outcome %q must increase by one", outcome)
		require.InDelta(t, metadataBefore[outcome], attemptCount(t, operationMetadata, outcome), 0.01, "metadata attempts with outcome %q must stay unchanged", outcome)
	}
}

func testCertificatePEM(t *testing.T, serial int64, ca bool) string {
	t.Helper()
	key, err := mldsa.GenerateKey(mldsa.MLDSA44())
	require.NoError(t, err)
	cert := &x509.Certificate{
		SerialNumber:          big.NewInt(serial),
		Subject:               pkix.Name{CommonName: "test CF1 certificate"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		BasicConstraintsValid: true,
		IsCA:                  ca,
		KeyUsage:              x509.KeyUsageDigitalSignature,
	}
	if ca {
		cert.KeyUsage = x509.KeyUsageCertSign
	}
	der, err := x509.CreateCertificate(nil, cert, cert, key.Public(), key)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: certificatePEMType, Bytes: der}))
}
