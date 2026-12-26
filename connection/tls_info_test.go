package connection

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"math/big"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestEdgeTLSInfoFromHandshake(t *testing.T) {
	t.Parallel()
	classicalKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	pqKey, err := mldsa.GenerateKey(mldsa.MLDSA44())
	require.NoError(t, err)

	for _, tc := range []struct {
		name  string
		key   crypto.Signer
		curve tls.CurveID
		want  TLSInfo
	}{
		{"classical fallback", classicalKey, tls.CurveP256, TLSInfo{"CurveP256", "ECDSA"}},
		{"post-quantum", pqKey, tls.X25519MLKEM768, TLSInfo{"X25519MLKEM768", "ML-DSA-44"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			now := time.Now()
			root := &x509.Certificate{
				SerialNumber: big.NewInt(1), IsCA: true, BasicConstraintsValid: true,
				KeyUsage: x509.KeyUsageCertSign, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
			}
			rootDER, err := x509.CreateCertificate(rand.Reader, root, root, classicalKey.Public(), classicalKey)
			require.NoError(t, err)
			rootCert, err := x509.ParseCertificate(rootDER)
			require.NoError(t, err)
			roots := x509.NewCertPool()
			roots.AddCert(rootCert)
			leaf := &x509.Certificate{
				SerialNumber: big.NewInt(2), DNSNames: []string{"edge.example"},
				KeyUsage: x509.KeyUsageDigitalSignature, NotBefore: root.NotBefore, NotAfter: root.NotAfter,
			}
			leafDER, err := x509.CreateCertificate(rand.Reader, leaf, rootCert, tc.key.Public(), classicalKey)
			require.NoError(t, err)

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
				MinVersion: tls.VersionTLS13, CurvePreferences: []tls.CurveID{tc.curve},
				Certificates: []tls.Certificate{{Certificate: [][]byte{leafDER}, PrivateKey: tc.key}},
			})
			require.NoError(t, err)
			defer func() { _ = listener.Close() }()
			serverDone := make(chan error, 1)
			go func() {
				conn, err := listener.Accept()
				if err != nil {
					serverDone <- err
					return
				}
				defer func() { _ = conn.Close() }()
				serverDone <- conn.(*tls.Conn).HandshakeContext(ctx)
			}()
			dialer := &tls.Dialer{Config: &tls.Config{
				MinVersion: tls.VersionTLS13, ServerName: "edge.example", RootCAs: roots,
				CurvePreferences: []tls.CurveID{tls.X25519MLKEM768, tls.CurveP256},
			}}
			conn, err := dialer.DialContext(ctx, "tcp", listener.Addr().String())
			require.NoError(t, err)
			defer func() { _ = conn.Close() }()
			require.NoError(t, <-serverDone)
			state := conn.(*tls.Conn).ConnectionState()
			require.Equal(t, tc.want, edgeTLSInfo(&state))
		})
	}
}
