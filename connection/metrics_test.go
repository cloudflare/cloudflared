package connection

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
)

func TestConnectionTLSInfoReconnect(t *testing.T) {
	t.Parallel()

	original := TLSInfo{KeyExchange: "X25519MLKEM768", SignatureAlgorithm: "ML-DSA-44"}
	for _, tc := range []struct {
		name string
		info TLSInfo
	}{
		{name: "same algorithms", info: original},
		{name: "different algorithms", info: TLSInfo{KeyExchange: "CurveP256", SignatureAlgorithm: "ECDSA"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			gauge := prometheus.NewGaugeVec(
				prometheus.GaugeOpts{Name: "connection_tls_info", Help: "Negotiated edge TLS algorithms."},
				[]string{"connection_id", "key_exchange", "signature_algorithm"},
			)
			registry := prometheus.NewRegistry()
			registry.MustRegister(gauge)
			metrics := &tunnelMetrics{connectionTLSInfo: gauge}

			assertTLSMetric := func(info TLSInfo) {
				t.Helper()
				families, err := registry.Gather()
				require.NoError(t, err)
				require.Len(t, families, 1)
				samples := families[0].GetMetric()
				require.Len(t, samples, 1)
				require.InDelta(t, 1, samples[0].GetGauge().GetValue(), 0)
				labels := make(map[string]string)
				for _, label := range samples[0].GetLabel() {
					labels[label.GetName()] = label.GetValue()
				}
				require.Equal(t, map[string]string{
					"connection_id":       "1",
					"key_exchange":        info.KeyExchange,
					"signature_algorithm": info.SignatureAlgorithm,
				}, labels)
			}

			cleanupOld := metrics.registerConnectionTLSInfo(1, original)
			assertTLSMetric(original)

			// The replacement registers before the old handler finishes cleanup.
			cleanupCurrent := metrics.registerConnectionTLSInfo(1, tc.info)
			assertTLSMetric(tc.info)

			cleanupOld()
			assertTLSMetric(tc.info)

			cleanupCurrent()
			families, err := registry.Gather()
			require.NoError(t, err)
			require.Empty(t, families)
		})
	}
}
