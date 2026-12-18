package ingress

import (
	"crypto/tls"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/cloudflare/cloudflared/config"
)

func newMatchSNIService(t *testing.T, rawURL string) *httpService {
	t.Helper()
	u, err := url.Parse(rawURL)
	require.NoError(t, err)
	svc := &httpService{url: u}
	require.NoError(t, svc.start(TestLogger, nil, OriginRequestConfig{
		ConnectTimeout:       config.CustomDuration{Duration: 5 * time.Second},
		TLSTimeout:           config.CustomDuration{Duration: 5 * time.Second},
		KeepAliveTimeout:     config.CustomDuration{Duration: 90 * time.Second},
		KeepAliveConnections: 100,
		NoTLSVerify:          true,
		MatchSNIToHost:       true,
	}))
	return svc
}

// An origin that, like Google IAP, rejects a request whose Host does not match the SNI of the TLS connection
// it arrived on.
func newStrictSNIOrigin(t *testing.T) *httptest.Server {
	t.Helper()
	origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || r.TLS.ServerName != r.Host {
			w.WriteHeader(http.StatusMisdirectedRequest)
			return
		}
		_, _ = io.WriteString(w, "ok")
	}))
	origin.EnableHTTP2 = false
	origin.TLS = &tls.Config{MinVersion: tls.VersionTLS12}
	origin.StartTLS()
	t.Cleanup(origin.Close)
	return origin
}

func doRequest(t *testing.T, svc *httpService, originURL, host string) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, originURL, nil)
	require.NoError(t, err)
	req.Host = host
	resp, err := svc.RoundTrip(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

// Sequential requests for different hosts must not reuse an origin connection that was dialed for another SNI.
func TestMatchSNIToHostDoesNotReuseConnectionsAcrossHosts(t *testing.T) {
	origin := newStrictSNIOrigin(t)
	svc := newMatchSNIService(t, origin.URL)

	for _, host := range []string{"a.example.test", "b.example.test", "a.example.test", "c.example.test", "b.example.test"} {
		assert.Equal(t, http.StatusOK, doRequest(t, svc, origin.URL, host), "host %s", host)
	}
}

// Concurrent requests for different hosts must each be sent with their own SNI.
func TestMatchSNIToHostConcurrentHosts(t *testing.T) {
	origin := newStrictSNIOrigin(t)
	svc := newMatchSNIService(t, origin.URL)

	hosts := []string{"a.example.test", "b.example.test", "c.example.test", "d.example.test"}
	var wg sync.WaitGroup
	var mu sync.Mutex
	failures := map[string]int{}
	// Bound the number of simultaneous dials so the loopback listener's backlog is not overflowed.
	sem := make(chan struct{}, 16)
	for i := 0; i < 200; i++ {
		host := hosts[i%len(hosts)]
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			req, err := http.NewRequest(http.MethodGet, origin.URL, nil)
			if err != nil {
				return
			}
			req.Host = host
			resp, err := svc.RoundTrip(req)
			if err != nil {
				mu.Lock()
				failures[host+" (error: "+err.Error()+")"]++
				mu.Unlock()
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				mu.Lock()
				failures[host]++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	assert.Empty(t, failures)
}
