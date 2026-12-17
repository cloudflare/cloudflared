package connection

import (
	"sync"

	"github.com/prometheus/client_golang/prometheus"
)

const (
	MetricsNamespace = "cloudflared"
	TunnelSubsystem  = "tunnel"
	configSubsystem  = "config"
)

type localConfigMetrics struct {
	pushes       prometheus.Counter
	pushesErrors prometheus.Counter
}

type connectionTLSLabels struct {
	connectionID       string
	keyExchange        string
	signatureAlgorithm string
}

type tunnelMetrics struct {
	serverLocations *prometheus.GaugeVec
	// locationLock is a mutex for oldServerLocations
	locationLock sync.Mutex
	// oldServerLocations stores the last server the tunnel was connected to
	oldServerLocations map[string]string
	connectionTLSInfo  *prometheus.GaugeVec
	tlsInfoLock        sync.Mutex
	tlsInfoOwners      map[uint8]*connectionTLSLabels

	regSuccess *prometheus.CounterVec
	regFail    *prometheus.CounterVec

	userHostnamesCounts *prometheus.CounterVec

	localConfigMetrics *localConfigMetrics
}

//nolint:promlinter // Preserve existing metric names for compatibility.
func newLocalConfigMetrics() *localConfigMetrics {
	pushesMetric := prometheus.NewCounter(
		prometheus.CounterOpts{
			Namespace: MetricsNamespace,
			Subsystem: configSubsystem,
			Name:      "local_config_pushes",
			Help:      "Number of local configuration pushes to the edge",
		},
	)

	pushesErrorsMetric := prometheus.NewCounter(
		prometheus.CounterOpts{
			Namespace: MetricsNamespace,
			Subsystem: configSubsystem,
			Name:      "local_config_pushes_errors",
			Help:      "Number of errors occurred during local configuration pushes",
		},
	)

	prometheus.MustRegister(
		pushesMetric,
		pushesErrorsMetric,
	)

	return &localConfigMetrics{
		pushes:       pushesMetric,
		pushesErrors: pushesErrorsMetric,
	}
}

// Metrics that can be collected without asking the edge
//
//nolint:promlinter // Preserve existing metric names for compatibility.
func initTunnelMetrics() *tunnelMetrics {
	serverLocations := prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Namespace: MetricsNamespace,
			Subsystem: TunnelSubsystem,
			Name:      "server_locations",
			Help:      "Where each tunnel is connected to. 1 means current location, 0 means previous locations.",
		},
		[]string{"connection_id", "edge_location"},
	)
	prometheus.MustRegister(serverLocations)

	connectionTLSInfo := prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Namespace: MetricsNamespace,
			Subsystem: TunnelSubsystem,
			Name:      "connection_tls_info",
			Help:      "TLS key exchange and leaf signing key for each registered edge connection.",
		},
		[]string{"connection_id", "key_exchange", "signature_algorithm"},
	)
	prometheus.MustRegister(connectionTLSInfo)

	registerFail := prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: MetricsNamespace,
			Subsystem: TunnelSubsystem,
			Name:      "tunnel_register_fail",
			Help:      "Count of tunnel registration errors by type",
		},
		[]string{"error", "rpcName"},
	)
	prometheus.MustRegister(registerFail)

	userHostnamesCounts := prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: MetricsNamespace,
			Subsystem: TunnelSubsystem,
			Name:      "user_hostnames_counts",
			Help:      "Which user hostnames cloudflared is serving",
		},
		[]string{"userHostname"},
	)
	prometheus.MustRegister(userHostnamesCounts)

	registerSuccess := prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: MetricsNamespace,
			Subsystem: TunnelSubsystem,
			Name:      "tunnel_register_success",
			Help:      "Count of successful tunnel registrations",
		},
		[]string{"rpcName"},
	)
	prometheus.MustRegister(registerSuccess)

	return &tunnelMetrics{
		serverLocations:     serverLocations,
		oldServerLocations:  make(map[string]string),
		connectionTLSInfo:   connectionTLSInfo,
		regSuccess:          registerSuccess,
		regFail:             registerFail,
		userHostnamesCounts: userHostnamesCounts,
		localConfigMetrics:  newLocalConfigMetrics(),
	}
}

func (t *tunnelMetrics) registerServerLocation(connectionID, loc string) {
	t.locationLock.Lock()
	defer t.locationLock.Unlock()
	if oldLoc, ok := t.oldServerLocations[connectionID]; ok && oldLoc == loc {
		return
	} else if ok {
		t.serverLocations.WithLabelValues(connectionID, oldLoc).Dec()
	}
	t.serverLocations.WithLabelValues(connectionID, loc).Inc()
	t.oldServerLocations[connectionID] = loc
}

// registerConnectionTLSInfo records the latest negotiated TLS algorithms for a
// connection index and returns a cleanup function for the caller to defer.
// A replacement removes the previous sample if the algorithms changed. The old
// handler's cleanup leaves the replacement's sample in place in either case.
func (t *tunnelMetrics) registerConnectionTLSInfo(connIndex uint8, info TLSInfo) func() {
	labels := connectionTLSLabels{
		connectionID:       uint8ToString(connIndex),
		keyExchange:        info.KeyExchange,
		signatureAlgorithm: info.SignatureAlgorithm,
	}
	labelValues := []string{labels.connectionID, labels.keyExchange, labels.signatureAlgorithm}

	t.tlsInfoLock.Lock()
	if t.tlsInfoOwners == nil {
		t.tlsInfoOwners = make(map[uint8]*connectionTLSLabels)
	}

	if previous := t.tlsInfoOwners[connIndex]; previous != nil && *previous != labels {
		t.connectionTLSInfo.DeleteLabelValues(previous.connectionID, previous.keyExchange, previous.signatureAlgorithm)
	}

	// The address distinguishes registrations even when their labels match.
	t.tlsInfoOwners[connIndex] = &labels
	t.connectionTLSInfo.WithLabelValues(labelValues...).Set(1)
	t.tlsInfoLock.Unlock()

	return func() {
		t.tlsInfoLock.Lock()
		defer t.tlsInfoLock.Unlock()

		if t.tlsInfoOwners[connIndex] == &labels {
			t.connectionTLSInfo.DeleteLabelValues(labelValues...)
			delete(t.tlsInfoOwners, connIndex)
		}
	}
}

var tunnelMetricsInternal struct {
	sync.Once
	metrics *tunnelMetrics
}

func newTunnelMetrics() *tunnelMetrics {
	tunnelMetricsInternal.Do(func() {
		tunnelMetricsInternal.metrics = initTunnelMetrics()
	})
	return tunnelMetricsInternal.metrics
}
