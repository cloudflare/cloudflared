package proxy

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/cloudflare/cloudflared/config"
	"github.com/cloudflare/cloudflared/connection"
	cfdflow "github.com/cloudflare/cloudflared/flow"
	"github.com/cloudflare/cloudflared/ingress"
	"github.com/cloudflare/cloudflared/tracing"
)

const (
	totalRequestsName  = "cloudflared_tunnel_total_requests"
	responseByCodeName = "cloudflared_tunnel_response_by_code"
	requestErrorsName  = "cloudflared_tunnel_request_errors"
)

type sample struct {
	name   string
	labels map[string]string
	value  float64
}

func gatherSamples(t *testing.T, registry *prometheus.Registry) []sample {
	t.Helper()
	families, err := registry.Gather()
	require.NoError(t, err)

	var samples []sample
	for _, family := range families {
		for _, metric := range family.GetMetric() {
			labels := map[string]string{}
			for _, pair := range metric.GetLabel() {
				labels[pair.GetName()] = pair.GetValue()
			}
			samples = append(samples, sample{family.GetName(), labels, metric.GetCounter().GetValue()})
		}
	}
	return samples
}

func TestParseOptionalLabels(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		values   []string
		expected optionalLabels
		unknown  string
	}{
		{name: "none"},
		{name: "empty value", values: []string{""}},
		{
			name:   "comma separated",
			values: []string{"request.hostname, request.method,response.hostname"},
			expected: optionalLabels{
				request:  []string{"hostname", "method"},
				response: []string{"hostname"},
			},
		},
		{
			name:     "repeated",
			values:   []string{"request.method", "response.hostname", "request.hostname"},
			expected: optionalLabels{request: []string{"method", "hostname"}, response: []string{"hostname"}},
		},
		{
			name:     "duplicates",
			values:   []string{"request.method,request.method", "request.method"},
			expected: optionalLabels{request: []string{"method"}},
		},
		{name: "no prefix", values: []string{"request.hostname,method"}, unknown: "method"},
		{
			name:     "protocol",
			values:   []string{"request.protocol"},
			expected: optionalLabels{request: []string{"protocol"}},
		},
		{name: "wrong prefix", values: []string{"response.method"}, unknown: "response.method"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			labels, err := parseOptionalLabels(test.values)
			if test.unknown != "" {
				require.ErrorContains(t, err, fmt.Sprintf("unknown metrics label %q", test.unknown))
				return
			}
			require.NoError(t, err)
			require.Equal(t, test.expected, labels)
		})
	}
}

func TestMethodLabel(t *testing.T) {
	t.Parallel()

	for _, method := range []string{
		"CONNECT", "DELETE", "GET", "HEAD", "OPTIONS", "PATCH", "POST", "PUT", "QUERY", "TRACE",
	} {
		require.Equal(t, method, methodLabel(method))
		require.Equal(t, method, methodLabel(strings.ToLower(method)))
	}
	for _, method := range []string{"", "PROPFIND", "MADE-UP", "\xff"} {
		require.Equal(t, "OTHER", methodLabel(method))
	}
}

// These tests replace the package-level request metrics, so they must not run in parallel.
func TestRequestMetricsLabels(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusCreated)
		}
	}))
	t.Cleanup(origin.Close)

	unreachable := httptest.NewServer(http.NotFoundHandler())
	unreachable.Close()

	type request struct{ method, host string }
	sent := []request{
		{http.MethodGet, "app.example.com"},
		{http.MethodPost, "app.example.com"},
		{http.MethodGet, "a.wild.example.com"},
		{http.MethodGet, "b.wild.example.com"},
		{"PROPFIND", "random-1.invalid"},
		{"MADE-UP", "random-2.invalid"},
		{http.MethodGet, "down.example.com"},
	}

	type labels = map[string]string
	unlabelledCounts := []sample{
		{requestErrorsName, labels{}, 1},
		{totalRequestsName, labels{}, 7},
	}
	unlabelledStart := []sample{
		{requestErrorsName, labels{}, 0},
		{totalRequestsName, labels{}, 0},
	}

	tests := []struct {
		name          string
		labels        []string
		beforeTraffic []sample
		afterTraffic  []sample
	}{
		{
			name:          "default is unchanged",
			beforeTraffic: unlabelledStart,
			afterTraffic: append([]sample{
				{responseByCodeName, labels{"status_code": "200"}, 5},
				{responseByCodeName, labels{"status_code": "201"}, 1},
			}, unlabelledCounts...),
		},
		{
			name:   "request labels",
			labels: []string{"request.hostname,request.method"},
			afterTraffic: []sample{
				{requestErrorsName, labels{"hostname": "down.example.com", "method": "GET"}, 1},
				{responseByCodeName, labels{"status_code": "200"}, 5},
				{responseByCodeName, labels{"status_code": "201"}, 1},
				{totalRequestsName, labels{"hostname": "app.example.com", "method": "GET"}, 1},
				{totalRequestsName, labels{"hostname": "app.example.com", "method": "POST"}, 1},
				{totalRequestsName, labels{"hostname": "*.wild.example.com", "method": "GET"}, 2},
				{totalRequestsName, labels{"hostname": "*", "method": "OTHER"}, 2},
				{totalRequestsName, labels{"hostname": "down.example.com", "method": "GET"}, 1},
			},
		},
		{
			name:          "response hostname",
			labels:        []string{"response.hostname"},
			beforeTraffic: unlabelledStart,
			afterTraffic: append([]sample{
				{responseByCodeName, labels{"hostname": "app.example.com", "status_code": "200"}, 1},
				{responseByCodeName, labels{"hostname": "app.example.com", "status_code": "201"}, 1},
				{responseByCodeName, labels{"hostname": "*.wild.example.com", "status_code": "200"}, 2},
				{responseByCodeName, labels{"hostname": "*", "status_code": "200"}, 2},
			}, unlabelledCounts...),
		},
		{
			name:   "all labels",
			labels: []string{"request.hostname", "request.method", "response.hostname"},
			afterTraffic: []sample{
				{requestErrorsName, labels{"hostname": "down.example.com", "method": "GET"}, 1},
				{totalRequestsName, labels{"hostname": "app.example.com", "method": "GET"}, 1},
				{totalRequestsName, labels{"hostname": "app.example.com", "method": "POST"}, 1},
				{totalRequestsName, labels{"hostname": "*.wild.example.com", "method": "GET"}, 2},
				{totalRequestsName, labels{"hostname": "*", "method": "OTHER"}, 2},
				{totalRequestsName, labels{"hostname": "down.example.com", "method": "GET"}, 1},
				{responseByCodeName, labels{"hostname": "app.example.com", "status_code": "200"}, 1},
				{responseByCodeName, labels{"hostname": "app.example.com", "status_code": "201"}, 1},
				{responseByCodeName, labels{"hostname": "*.wild.example.com", "status_code": "200"}, 2},
				{responseByCodeName, labels{"hostname": "*", "status_code": "200"}, 2},
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			previous := requests
			t.Cleanup(func() { requests = previous })
			registry := prometheus.NewRegistry()
			require.NoError(t, RegisterRequestMetrics(registry, test.labels))
			require.ElementsMatch(t, test.beforeTraffic, gatherSamples(t, registry))

			log := zerolog.Nop()
			rules, err := ingress.ParseIngress(&config.Configuration{
				TunnelID: t.Name(),
				Ingress: []config.UnvalidatedIngressRule{
					{Hostname: "app.example.com", Service: origin.URL},
					{Hostname: "*.wild.example.com", Service: origin.URL},
					{Hostname: "down.example.com", Service: unreachable.URL},
					{Service: origin.URL},
				},
			})
			require.NoError(t, err)
			require.NoError(t, rules.StartOrigins(&log, t.Context().Done()))
			originDialer := ingress.NewOriginDialer(ingress.OriginConfig{
				DefaultDialer:   testDefaultDialer,
				TCPWriteTimeout: time.Second,
			}, &log)
			proxy := NewOriginProxy(rules, originDialer, testTags, cfdflow.NewLimiter(0), &log)

			for _, r := range sent {
				req, err := http.NewRequestWithContext(t.Context(), r.method, "http://"+r.host, nil)
				require.NoError(t, err)
				err = proxy.ProxyHTTP(newMockHTTPRespWriter(), tracing.NewTracedHTTPRequest(req, 0, &log), false)
				if r.host == "down.example.com" {
					require.Error(t, err)
				} else {
					require.NoError(t, err)
				}
			}
			require.ElementsMatch(t, test.afterTraffic, gatherSamples(t, registry))
		})
	}
}

func TestRequestMetricsCountRejectedRequests(t *testing.T) {
	previous := requests
	t.Cleanup(func() { requests = previous })
	registry := prometheus.NewRegistry()
	require.NoError(t, RegisterRequestMetrics(registry, []string{"request.hostname", "request.method"}))

	log := zerolog.Nop()
	proxy := NewOriginProxyWithHTTPRequestAuthorizer(
		ingress.Ingress{}, nil, nil, cfdflow.NewLimiter(0), &mockHTTPRequestAuthorizer{}, &log,
	)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://quick.example.com", nil)
	require.NoError(t, err)
	require.NoError(t, proxy.ProxyHTTP(newMockHTTPRespWriter(), tracing.NewTracedHTTPRequest(req, 0, &log), false))

	require.Equal(t, []sample{
		{totalRequestsName, map[string]string{"method": "GET"}, 1},
	}, gatherSamples(t, registry))
}

// WebSockets are counted as requests when they start. The 101 response is not counted.
func TestRequestMetricsWebsocket(t *testing.T) {
	previous := requests
	t.Cleanup(func() { requests = previous })
	registry := prometheus.NewRegistry()
	require.NoError(t, RegisterRequestMetrics(registry, []string{"request.hostname", "request.method", "request.protocol", "response.hostname"}))

	upgraded := make(chan struct{})
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Connection", "Upgrade")
		w.Header().Set("Upgrade", "websocket")
		w.WriteHeader(http.StatusSwitchingProtocols)
		conn, _, err := http.NewResponseController(w).Hijack()
		if err == nil {
			_ = conn.Close()
		}
		close(upgraded)
	}))
	t.Cleanup(origin.Close)

	log := zerolog.Nop()
	rules, err := ingress.ParseIngress(&config.Configuration{
		TunnelID: t.Name(),
		Ingress: []config.UnvalidatedIngressRule{
			{Hostname: "ws.example.com", Service: origin.URL},
			{Service: "http_status:404"},
		},
	})
	require.NoError(t, err)
	require.NoError(t, rules.StartOrigins(&log, t.Context().Done()))
	proxy := NewOriginProxy(rules, nil, nil, cfdflow.NewLimiter(0), &log)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://ws.example.com", http.NoBody)
	require.NoError(t, err)
	writer := newMockHTTPRespWriter()
	require.NoError(t, proxy.ProxyHTTP(writer, tracing.NewTracedHTTPRequest(req, 0, &log), true))
	<-upgraded
	require.Equal(t, http.StatusSwitchingProtocols, writer.Code)

	require.Equal(t, []sample{
		{totalRequestsName, map[string]string{"hostname": "ws.example.com", "method": "GET", "protocol": "websocket"}, 1},
	}, gatherSamples(t, registry))

	// Built-in responses are counted.
	req, err = http.NewRequestWithContext(t.Context(), http.MethodGet, "http://unknown.example.com", nil)
	require.NoError(t, err)
	require.NoError(t, proxy.ProxyHTTP(newMockHTTPRespWriter(), tracing.NewTracedHTTPRequest(req, 0, &log), false))
	require.Contains(t, gatherSamples(t, registry),
		sample{responseByCodeName, map[string]string{"hostname": "*", "status_code": "404"}, 1})
}

func TestProtocolLabel(t *testing.T) {
	t.Parallel()

	for contentType, expected := range map[string]string{
		"":                                "http",
		"application/json":                "http",
		"application/grpc":                "grpc",
		"application/grpc+proto":          "grpc",
		"Application/gRPC; charset=utf-8": "grpc",
		"application/grpc-web":            "grpc",
		"application/grpc-web+proto":      "grpc",
	} {
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		req.Header.Set("Content-Type", contentType)
		require.Equal(t, expected, protocolLabel(req, false))
		require.Equal(t, "websocket", protocolLabel(req, true))
	}
}

// A gRPC call is a POST with status 200, even if it fails.
func TestRequestMetricsGRPC(t *testing.T) {
	previous := requests
	t.Cleanup(func() { requests = previous })
	registry := prometheus.NewRegistry()
	require.NoError(t, RegisterRequestMetrics(registry, []string{"request.method", "request.protocol", "response.hostname"}))

	origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			w.WriteHeader(http.StatusHTTPVersionNotSupported)
			return
		}
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Trailer", "Grpc-Status")
		w.WriteHeader(http.StatusOK)
		w.Header().Set("Grpc-Status", "13")
	}))
	origin.EnableHTTP2 = true
	origin.StartTLS()
	t.Cleanup(origin.Close)

	log := zerolog.Nop()
	enabled := true
	rules, err := ingress.ParseIngress(&config.Configuration{
		TunnelID: t.Name(),
		Ingress: []config.UnvalidatedIngressRule{{
			Service:       origin.URL,
			OriginRequest: config.OriginRequestConfig{Http2Origin: &enabled, NoTLSVerify: &enabled},
		}},
	})
	require.NoError(t, err)
	require.NoError(t, rules.StartOrigins(&log, t.Context().Done()))
	proxy := NewOriginProxy(rules, nil, nil, cfdflow.NewLimiter(0), &log)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://grpc.example.com/pkg.Service/Method", http.NoBody)
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/grpc")
	require.NoError(t, proxy.ProxyHTTP(newMockHTTPRespWriter(), tracing.NewTracedHTTPRequest(req, 0, &log), false))

	require.ElementsMatch(t, []sample{
		{totalRequestsName, map[string]string{"method": "POST", "protocol": "grpc"}, 1},
		{responseByCodeName, map[string]string{"hostname": "*", "status_code": "200"}, 1},
	}, gatherSamples(t, registry))
}

func TestRequestMetricsTCP(t *testing.T) {
	previous := requests
	t.Cleanup(func() { requests = previous })
	registry := prometheus.NewRegistry()
	require.NoError(t, RegisterRequestMetrics(registry, []string{"request.hostname", "request.method", "request.protocol"}))

	log := zerolog.Nop()
	proxy := NewOriginProxy(ingress.Ingress{}, nil, nil, cfdflow.NewLimiter(0), &log)
	require.Error(t, proxy.ProxyTCP(t.Context(), nil, &connection.TCPRequest{Dest: "not an address"}))

	// Requests with and without a hostname and method are exposed together.
	httpRequest := httptest.NewRequest(http.MethodGet, "/", nil)
	requests.countRequest(requestInfo{rule: &ingress.Rule{Hostname: "app.example.com"}, req: httpRequest})

	tcp := map[string]string{"protocol": "tcp"}
	expected := []sample{
		{totalRequestsName, tcp, 1},
		{totalRequestsName, map[string]string{"hostname": "app.example.com", "method": "GET", "protocol": "http"}, 1},
		{requestErrorsName, tcp, 1},
	}
	// Collecting the metrics must not change them.
	for range 2 {
		require.ElementsMatch(t, expected, gatherSamples(t, registry))
	}

	recorder := httptest.NewRecorder()
	promhttp.HandlerFor(registry, promhttp.HandlerOpts{}).ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	require.Contains(t, recorder.Body.String(), "cloudflared_tunnel_total_requests{protocol=\"tcp\"} 1\n")
	require.NotContains(t, recorder.Body.String(), `=""`)
}

// Counting must not add allocations, whether labels are enabled or not. This test cannot run in parallel, because the allocations of
// other tests would be counted.
func TestRequestMetricsAllocations(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	// Converting these to one case would allocate.
	req.Method = "post"
	req.Header.Set("Content-Type", "Application/gRPC+proto")
	info := requestInfo{rule: &ingress.Rule{Hostname: "app.example.com"}, req: req}

	disabled := newRequestMetrics(optionalLabels{})
	enabled := newRequestMetrics(optionalLabels{
		request:  []string{hostnameMetricLabel, methodMetricLabel, protocolMetricLabel},
		response: []string{hostnameMetricLabel},
	})
	for _, metrics := range []*requestMetrics{disabled, enabled} {
		require.Zero(t, testing.AllocsPerRun(100, func() {
			metrics.countRequest(info)
			metrics.countError(info)
		}))
	}

	// Converting the status code to a string already allocated before labels were added.
	original := prometheus.NewCounterVec(
		prometheus.CounterOpts{Name: "original_total", Help: "Count of responses without optional labels"},
		[]string{statusCodeMetricLabel},
	)
	statusCode := http.StatusOK
	expected := testing.AllocsPerRun(100, func() { original.WithLabelValues(strconv.Itoa(statusCode)).Inc() })
	for _, metrics := range []*requestMetrics{disabled, enabled} {
		require.InDelta(t, expected, testing.AllocsPerRun(100, func() { metrics.countResponse(statusCode, info) }), 0)
	}
}
