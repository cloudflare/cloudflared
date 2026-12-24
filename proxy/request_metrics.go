package proxy

import (
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/cloudflare/cloudflared/connection"
	"github.com/cloudflare/cloudflared/ingress"
)

const (
	hostnameMetricLabel   = "hostname"
	methodMetricLabel     = "method"
	protocolMetricLabel   = "protocol"
	statusCodeMetricLabel = "status_code"

	// maxLabels is the most labels that a metric can have. A constant size keeps the list of values on the stack.
	maxLabels = 3

	// catchAllHostname is the hostname label of a rule that matches every hostname.
	catchAllHostname = "*"
	// otherMethod groups the methods that HTTP does not define, because clients can send any number of them.
	otherMethod = "OTHER"
	// methodQuery is defined by RFC 10008. net/http has no constant for it.
	methodQuery = "QUERY"

	protocolHTTP      = "http"
	protocolGRPC      = "grpc"
	protocolWebsocket = "websocket"
	protocolTCP       = "tcp"
)

// httpMethods has the most common methods first.
var httpMethods = [...]string{
	http.MethodGet, http.MethodPost, http.MethodHead, http.MethodOptions, http.MethodPut, http.MethodPatch,
	http.MethodDelete, http.MethodConnect, http.MethodTrace, methodQuery,
}

// requests holds the metrics. RegisterRequestMetrics replaces it at startup, before any request is served.
var requests = newRequestMetrics(optionalLabels{})

// optionalLabels are the names of the labels that the user added to the request and to the response metrics.
type optionalLabels struct {
	request  []string
	response []string
}

// parseOptionalLabels accepts both repeated and comma-separated values.
func parseOptionalLabels(values []string) (optionalLabels, error) {
	var labels optionalLabels
	add := func(names *[]string, name string) {
		if !slices.Contains(*names, name) {
			*names = append(*names, name)
		}
	}
	for _, value := range values {
		for label := range strings.SplitSeq(value, ",") {
			switch label = strings.TrimSpace(label); label {
			case "":
			case "request.hostname":
				add(&labels.request, hostnameMetricLabel)
			case "request.method":
				add(&labels.request, methodMetricLabel)
			case "request.protocol":
				add(&labels.request, protocolMetricLabel)
			case "response.hostname":
				add(&labels.response, hostnameMetricLabel)
			default:
				return optionalLabels{}, fmt.Errorf("unknown metrics label %q, supported labels are "+
					"request.hostname, request.method, request.protocol and response.hostname", label)
			}
		}
	}
	return labels, nil
}

// requestInfo is what the label values are taken from. A value is only worked out when its label is enabled, so
// labels that are not used cost nothing. The zero value is private network TCP, which has no hostname or method.
type requestInfo struct {
	// rule is nil if the request was rejected before a rule was selected.
	rule        *ingress.Rule
	req         *http.Request
	isWebsocket bool
}

// labelValue returns the value of an optional label.
func (r requestInfo) labelValue(name string) string {
	switch name {
	case hostnameMetricLabel:
		return hostnameLabel(r.rule)
	case methodMetricLabel:
		if r.req == nil {
			return ""
		}
		return methodLabel(r.req.Method)
	case protocolMetricLabel:
		if r.req == nil {
			return protocolTCP
		}
		return protocolLabel(r.req, r.isWebsocket)
	default:
		return ""
	}
}

// appendLabelValues appends the values of the given labels, in the same order.
func (r requestInfo) appendLabelValues(values, names []string) []string {
	for _, name := range names {
		values = append(values, r.labelValue(name))
	}
	return values
}

// hostnameLabel takes the hostname from the ingress rule and never from the request, so clients cannot create new
// time series.
func hostnameLabel(rule *ingress.Rule) string {
	switch {
	case rule == nil:
		return ""
	case rule.Hostname == "":
		return catchAllHostname
	default:
		return rule.Hostname
	}
}

// methodLabel returns the method in upper case if HTTP defines it (RFC 9110, PATCH and QUERY). Extensions such as
// WebDAV are not included.
func methodLabel(method string) string {
	for _, m := range httpMethods {
		if strings.EqualFold(method, m) {
			return m
		}
	}
	return otherMethod
}

func protocolLabel(req *http.Request, isWebsocket bool) string {
	switch {
	case isWebsocket:
		return protocolWebsocket
	case connection.IsGRPC(req.Header):
		return protocolGRPC
	default:
		return protocolHTTP
	}
}

type requestMetrics struct {
	labels         optionalLabels
	total          *prometheus.CounterVec
	errors         *prometheus.CounterVec
	responseByCode *prometheus.CounterVec
}

func newRequestMetrics(labels optionalLabels) *requestMetrics {
	newCounter := func(name, help string, labels []string) *prometheus.CounterVec {
		return prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: connection.MetricsNamespace,
				Subsystem: connection.TunnelSubsystem,
				Name:      name,
				Help:      help,
			},
			labels,
		)
	}

	// Responses are always counted by status code.
	responseByCodeLabels := append([]string{statusCodeMetricLabel}, labels.response...)

	m := &requestMetrics{
		labels:         labels,
		total:          newCounter("total_requests", "Amount of requests proxied through all the tunnels", labels.request),
		errors:         newCounter("request_errors", "Count of error proxying to origin", labels.request),
		responseByCode: newCounter("response_by_code", "Count of responses by HTTP status code", responseByCodeLabels),
	}
	if len(labels.request) == 0 {
		// Without labels these are plain counters, which are exposed as 0 before the first request.
		m.total.WithLabelValues()
		m.errors.WithLabelValues()
	}
	return m
}

// omitEmptyLabels leaves out the labels that have no value, such as the method of private network TCP. A CounterVec
// needs a value for every label, so they are removed when the metrics are collected.
type omitEmptyLabels struct {
	*prometheus.CounterVec
}

func (c omitEmptyLabels) Collect(ch chan<- prometheus.Metric) {
	metrics := make(chan prometheus.Metric)
	go func() {
		defer close(metrics)
		c.CounterVec.Collect(metrics)
	}()
	for metric := range metrics {
		ch <- metricWithoutEmptyLabels{metric}
	}
}

type metricWithoutEmptyLabels struct {
	prometheus.Metric
}

func (m metricWithoutEmptyLabels) Write(out *dto.Metric) error {
	if err := m.Metric.Write(out); err != nil {
		return err
	}
	isEmpty := func(label *dto.LabelPair) bool { return label.GetValue() == "" }
	if slices.ContainsFunc(out.GetLabel(), isEmpty) {
		// The metric keeps using its list of labels, so it must not be changed in place.
		out.Label = slices.DeleteFunc(slices.Clone(out.GetLabel()), isEmpty)
	}
	return nil
}

// RegisterRequestMetrics registers the metrics with the given optional labels. It must be called before any request is
// served, because the labels of a registered metric cannot change.
func RegisterRequestMetrics(registerer prometheus.Registerer, labels []string) error {
	optional, err := parseOptionalLabels(labels)
	if err != nil {
		return err
	}
	m := newRequestMetrics(optional)
	collectors := []prometheus.Collector{m.total, m.errors, m.responseByCode}
	if len(optional.request) > 0 {
		collectors = []prometheus.Collector{omitEmptyLabels{m.total}, omitEmptyLabels{m.errors}, m.responseByCode}
	}
	for _, collector := range collectors {
		if err := registerer.Register(collector); err != nil {
			return fmt.Errorf("failed to register request metrics: %w", err)
		}
	}
	requests = m
	return nil
}

func (m *requestMetrics) countRequest(info requestInfo) {
	incrementWithLabels(m.total, info, m.labels.request)
}

func (m *requestMetrics) countError(info requestInfo) {
	incrementWithLabels(m.errors, info, m.labels.request)
}

func incrementWithLabels(counter *prometheus.CounterVec, info requestInfo, names []string) {
	if len(names) == 0 {
		counter.WithLabelValues().Inc()
		return
	}
	counter.WithLabelValues(info.appendLabelValues(make([]string, 0, maxLabels), names)...).Inc()
}

func (m *requestMetrics) countResponse(statusCode int, info requestInfo) {
	code := strconv.Itoa(statusCode)
	if len(m.labels.response) == 0 {
		m.responseByCode.WithLabelValues(code).Inc()
		return
	}
	values := append(make([]string, 0, maxLabels), code)
	m.responseByCode.WithLabelValues(info.appendLabelValues(values, m.labels.response)...).Inc()
}
