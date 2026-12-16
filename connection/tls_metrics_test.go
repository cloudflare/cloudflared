package connection

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
)

func TestConnectionTLSInfoOverlappingRegistrations(t *testing.T) {
	t.Parallel()

	gauge := prometheus.NewGaugeVec(
		prometheus.GaugeOpts{Name: "connection_tls_info", Help: "Negotiated edge TLS algorithms."},
		[]string{"connection_id", "key_exchange", "signature_algorithm"},
	)
	registry := prometheus.NewRegistry()
	registry.MustRegister(gauge)
	metrics := &tunnelMetrics{connectionTLSInfo: gauge}
	info := TLSInfo{KeyExchange: "X25519MLKEM768", SignatureAlgorithm: "ML-DSA-44"}

	cleanupOld := metrics.registerConnectionTLSInfo(1, info)
	cleanupCurrent := metrics.registerConnectionTLSInfo(1, info)
	cleanupOld()

	families, err := registry.Gather()
	require.NoError(t, err)
	require.Len(t, families, 1)
	require.Len(t, families[0].GetMetric(), 1)
	require.InDelta(t, 1, families[0].GetMetric()[0].GetGauge().GetValue(), 0)

	cleanupCurrent()
	families, err = registry.Gather()
	require.NoError(t, err)
	require.Empty(t, families)
}
