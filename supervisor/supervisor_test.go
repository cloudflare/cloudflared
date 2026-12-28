package supervisor

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/cloudflare/cloudflared/bootstrap"
	"github.com/cloudflare/cloudflared/client"
	"github.com/cloudflare/cloudflared/connection"
	"github.com/cloudflare/cloudflared/features"
	"github.com/cloudflare/cloudflared/ingress/origins"
	"github.com/cloudflare/cloudflared/signal"
	"github.com/cloudflare/cloudflared/tlsconfig"
)

type bootstrapFetcherFunc func(context.Context, connection.Credentials, *client.Config, ...connection.Protocol) (*bootstrap.Response, error)

type stubBootstrapClient struct {
	fetchMetadata bootstrapFetcherFunc
	fetchRootCAs  func(context.Context) ([]*x509.Certificate, error)
}

func (s stubBootstrapClient) FetchMetadata(ctx context.Context, creds connection.Credentials, config *client.Config, protocols ...connection.Protocol) (*bootstrap.Response, error) {
	return s.fetchMetadata(ctx, creds, config, protocols...)
}

func (s stubBootstrapClient) FetchRootCAs(ctx context.Context) ([]*x509.Certificate, error) {
	return s.fetchRootCAs(ctx)
}

type startupFeatures features.FeatureSnapshot

func (f startupFeatures) Snapshot() features.FeatureSnapshot { return features.FeatureSnapshot(f) }

type regionChangeTunnelServer func(context.Context, uint8, *signal.Signal) error

func (f regionChangeTunnelServer) Serve(ctx context.Context, index uint8, _ *protocolFallback, connected *signal.Signal) error {
	return f(ctx, index, connected)
}

func newRegionChangeTunnelServer(t *testing.T, ctx context.Context, cancel context.CancelFunc, haConnections int32, notification error) (regionChangeTunnelServer, *atomic.Int32, *atomic.Int32) {
	t.Helper()

	var calls, oldActive atomic.Int32
	siblingReady := make(chan struct{})
	server := regionChangeTunnelServer(func(groupCtx context.Context, index uint8, connected *signal.Signal) error {
		call := calls.Add(1)

		// The first HA group must fully connect before reporting the region
		// change. Its other connection waits for the supervisor to cancel it.
		if call <= haConnections {
			oldActive.Add(1)
			defer oldActive.Add(-1)

			connected.Notify()
			if int32(index) == haConnections-1 {
				close(siblingReady)
				<-groupCtx.Done()
				if err := ctx.Err(); err != nil {
					t.Errorf("sibling must stop before the test context is cancelled: %v", err)
				}
				return groupCtx.Err()
			}

			select {
			case <-siblingReady:
				return notification
			case <-groupCtx.Done():
				return groupCtx.Err()
			}
		}

		// The replacement group may start only after every old connection
		// has exited. Stop the test once all replacements are connected.
		assert.Zero(t, oldActive.Load(), "new connections must follow complete old-group teardown")
		connected.Notify()
		if call == 2*haConnections {
			cancel()
		}

		<-groupCtx.Done()
		return groupCtx.Err()
	})
	return server, &calls, &oldActive
}

func setBootstrapFetcher(t *testing.T, s *Supervisor, fetch bootstrapFetcherFunc) *stubBootstrapClient {
	t.Helper()
	s.config.NamedTunnel = &connection.TunnelProperties{Credentials: connection.Credentials{
		AccountTag: "account", TunnelID: uuid.New(), TunnelSecret: []byte("secret"),
	}}
	s.config.ClientConfig = &client.Config{Version: "test", Arch: "darwin_arm64", ConnectorID: uuid.New()}
	stub := &stubBootstrapClient{fetchMetadata: fetch}
	s.bootstrapClient = stub
	return stub
}

func newStartupBootstrapSupervisor(t *testing.T, snapshot startupFeatures, fetch bootstrapFetcherFunc) (*Supervisor, *tls.Config) {
	t.Helper()

	s := newTestSupervisor(t, nil)
	s.config.HAConnections = 1
	selector, err := connection.NewProtocolSelector("quic", s.log.Logger())
	require.NoError(t, err)
	s.config.ProtocolSelector = selector
	s.config.OriginDNSService = origins.NewStaticDNSResolverService(nil, nil, s.log.Logger(), nil)
	s.config.EdgeCAOverride = true
	base := &tls.Config{ServerName: "default.example", NextProtos: []string{"test"}}
	s.config.EdgeTLSConfigs = map[connection.Protocol]*tls.Config{connection.QUIC: base, connection.HTTP2: base}
	setBootstrapFetcher(t, s, fetch)
	s.config.ClientConfig, err = client.NewConfig("test", "test", snapshot)
	require.NoError(t, err)
	return s, base
}

func TestStartupBootstrapUsesTunnelAPIURL(t *testing.T) {
	t.Parallel()
	s, base := newStartupBootstrapSupervisor(t, startupFeatures{FeaturesList: []string{features.FeatureTunnelBootstrap}}, nil)
	s.config.EdgeCAOverride = false
	base.RootCAs = x509.NewCertPool()
	certs, err := tlsconfig.GetCloudflareRootCA()
	require.NoError(t, err)
	require.NotEmpty(t, certs)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /mock/v1/root-ca", func(w http.ResponseWriter, _ *http.Request) {
		assert.NoError(t, pem.Encode(w, &pem.Block{Type: "CERTIFICATE", Bytes: certs[0].Raw}))
	})
	creds := s.config.NamedTunnel.Credentials
	mux.HandleFunc("POST /mock/v1/bootstrap", func(w http.ResponseWriter, _ *http.Request) {
		assert.NoError(t, json.NewEncoder(w).Encode(bootstrap.Response{
			AccountTag: creds.AccountTag, TunnelID: creds.TunnelID,
			SNI: map[string]string{"quic": "quic.mock.example", "http2": "h2.mock.example"},
		}))
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	s.config.TunnelAPIURL = server.URL + "/mock/"
	s.bootstrapClient, err = bootstrap.NewClientWithBaseURL(s.config.TunnelAPIURL, s.config.BootstrapBackoffRetries, s.log.Logger())
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	result, err := s.bootstrapAtStartup(ctx)
	require.NoError(t, err)
	require.NotNil(t, result)
	wantRoots := x509.NewCertPool()
	wantRoots.AddCert(certs[0])
	assert.True(t, result.EdgeTLSConfigs[connection.QUIC].RootCAs.Equal(wantRoots))
	assert.Equal(t, "quic.mock.example", result.EdgeTLSConfigs[connection.QUIC].ServerName)
}

func TestStartupBootstrap(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, responseQUIC, responseHTTP2, probeSNI string
		quickTunnelURL                              string
		caOverride                                  bool
	}{
		{name: "no probe SNI", responseQUIC: "quic.cftunnel.com", responseHTTP2: "h2.cftunnel.com"},
		{name: "bootstrap roots", responseQUIC: "quic.new.example", responseHTTP2: "http2.new.example", probeSNI: "probe.new.example"},
		{name: "CA override", responseQUIC: "quic.new.example", responseHTTP2: "http2.new.example", probeSNI: "probe.new.example", caOverride: true},
		{name: "quick tunnel", responseQUIC: "quic.new.example", responseHTTP2: "http2.new.example", probeSNI: "probe.new.example", quickTunnelURL: "test.trycloudflare.com"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var requests, rootRequests, attempts int
			var s *Supervisor
			snis := map[string]string{"quic": tc.responseQUIC, "http2": tc.responseHTTP2}
			if tc.probeSNI != "" {
				snis["probe"] = tc.probeSNI
			}
			fetch := func(_ context.Context, creds connection.Credentials, config *client.Config, protocols ...connection.Protocol) (*bootstrap.Response, error) {
				requests++
				assert.Zero(t, attempts, "bootstrap must run before the first edge attempt")
				assert.ElementsMatch(t, []connection.Protocol{connection.QUIC, connection.HTTP2}, protocols)
				assert.Equal(t, s.config.NamedTunnel.Credentials, creds)
				assert.Same(t, s.config.ClientConfig, config)
				return &bootstrap.Response{SNI: snis}, nil
			}
			s, base := newStartupBootstrapSupervisor(t, startupFeatures{FeaturesList: []string{features.FeatureTunnelBootstrap}}, fetch)
			s.config.NamedTunnel.QuickTunnelUrl = tc.quickTunnelURL
			base.RootCAs = x509.NewCertPool()
			certs, err := tlsconfig.GetCloudflareRootCA()
			require.NoError(t, err)
			require.NotEmpty(t, certs)
			wantRoots := base.RootCAs.Clone()
			s.config.EdgeCAOverride = tc.caOverride
			if !tc.caOverride {
				wantRoots.AddCert(certs[0])
			}
			stub, ok := s.bootstrapClient.(*stubBootstrapClient)
			require.True(t, ok)
			stub.fetchRootCAs = func(context.Context) ([]*x509.Certificate, error) {
				rootRequests++
				return certs[:1], nil
			}

			var bootstrapNotifications int
			startPrechecks := func(result StartupBootstrapResult) {
				bootstrapNotifications++
				assert.Zero(t, attempts)
				assert.Equal(t, tc.probeSNI, result.ProbeServerName)
				for _, protocol := range connection.ProtocolList {
					cfg := result.EdgeTLSConfigs[protocol]
					require.NotNil(t, cfg)
					assert.Same(t, s.config.EdgeTLSConfigs[protocol], cfg)
					assert.True(t, cfg.RootCAs.Equal(wantRoots))
				}
			}

			s.edgeTunnelServer = regionChangeTunnelServer(func(_ context.Context, _ uint8, connected *signal.Signal) error {
				attempts++
				assert.Equal(t, 1, requests)
				assert.Equal(t, tc.responseQUIC, s.config.EdgeTLSConfigs[connection.QUIC].ServerName)
				assert.Equal(t, tc.responseHTTP2, s.config.EdgeTLSConfigs[connection.HTTP2].ServerName)
				assert.Equal(t, base.NextProtos, s.config.EdgeTLSConfigs[connection.QUIC].NextProtos)
				if attempts == 1 {
					return &connection.ControlStreamError{Cause: connection.ErrDuplicateConnection}
				}
				connected.Notify()
				return nil
			})
			require.NoError(t, s.run(t.Context(), signal.New(make(chan struct{})), startPrechecks))
			require.Equal(t, 1, bootstrapNotifications)
			require.Equal(t, 2, attempts, "the second connection attempt must reuse the startup settings")
			require.Equal(t, 1, requests)
			if tc.caOverride {
				require.Zero(t, rootRequests)
			} else {
				require.Equal(t, 1, rootRequests)
			}
			require.Equal(t, "default.example", base.ServerName)
		})
	}
}

func TestStartupSkipsBootstrap(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name           string
		quickTunnelURL string
	}{
		{name: "named tunnel"},
		{name: "quick tunnel", quickTunnelURL: "test.trycloudflare.com"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fetch := func(context.Context, connection.Credentials, *client.Config, ...connection.Protocol) (*bootstrap.Response, error) {
				return nil, errors.New("unexpected bootstrap request")
			}
			s, base := newStartupBootstrapSupervisor(t, startupFeatures{}, fetch)
			s.config.NamedTunnel.QuickTunnelUrl = tc.quickTunnelURL
			var attempts int
			s.edgeTunnelServer = regionChangeTunnelServer(func(_ context.Context, _ uint8, connected *signal.Signal) error {
				attempts++
				assert.Same(t, base, s.config.EdgeTLSConfigs[connection.QUIC])
				assert.Same(t, base, s.config.EdgeTLSConfigs[connection.HTTP2])
				connected.Notify()
				return nil
			})
			startPrechecks := func(StartupBootstrapResult) { t.Error("unexpected bootstrapped pre-checks") }
			require.NoError(t, s.run(t.Context(), signal.New(make(chan struct{})), startPrechecks))
			require.Equal(t, 1, attempts)
		})
	}
}

func TestRegionChangeDrainsHAAndRefreshesOnce(t *testing.T) {
	t.Parallel()

	const haConnections = 2

	for _, notification := range []struct {
		name string
		err  error
	}{
		{"sentinel", connection.ErrRegionChanged},
		{"wrapped sentinel", fmt.Errorf("connection terminated: %w", connection.ErrRegionChanged)},
	} {
		t.Run(notification.name, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			certs, err := tlsconfig.GetCloudflareRootCA()
			require.NoError(t, err)
			require.NotEmpty(t, certs)
			base := &tls.Config{ServerName: "old.example", RootCAs: x509.NewCertPool()}
			wantRoots := base.RootCAs.Clone()
			wantRoots.AddCert(certs[0])
			server, calls, oldActive := newRegionChangeTunnelServer(t, ctx, cancel, haConnections, notification.err)

			s := newTestSupervisor(t, server)
			s.tunnelsConnecting = make(map[int]chan struct{})
			s.config.HAConnections = haConnections
			s.config.EdgeTLSConfigs = map[connection.Protocol]*tls.Config{connection.QUIC: base, connection.HTTP2: base}
			s.config.OriginDNSService = origins.NewStaticDNSResolverService(nil, nil, s.log.Logger(), nil)
			s.edgeTunnelServer = regionChangeTunnelServer(func(ctx context.Context, index uint8, connected *signal.Signal) error {
				assert.True(t, s.config.EdgeTLSConfigs[connection.QUIC].RootCAs.Equal(wantRoots), "edge trust must be loaded before dialing")
				return server(ctx, index, connected)
			})

			selector, err := connection.NewProtocolSelector("quic", s.log.Logger())
			require.NoError(t, err)
			s.config.ProtocolSelector = selector

			// The region-change refresh must run once, after the original group has drained and
			// before either replacement connection starts.
			var refreshes atomic.Int32
			var startupRoots *x509.CertPool
			var startupFetches int
			bootstrapClient := setBootstrapFetcher(t, s, func(_ context.Context, creds connection.Credentials, _ *client.Config, protocols ...connection.Protocol) (*bootstrap.Response, error) {
				if startupFetches == 0 {
					startupFetches++
					assert.Zero(t, calls.Load(), "startup bootstrap must precede any connections")
					assert.ElementsMatch(t, []connection.Protocol{connection.QUIC, connection.HTTP2}, protocols)
					startupRoots = s.config.EdgeTLSConfigs[connection.QUIC].RootCAs
					return &bootstrap.Response{SNI: map[string]string{"quic": "quic.startup.example", "http2": "h2.startup.example"}}, nil
				}
				assert.Equal(t, []connection.Protocol{connection.QUIC}, protocols)
				assert.Zero(t, oldActive.Load(), "bootstrap must follow complete old-group teardown")
				assert.Equal(t, int32(haConnections), calls.Load(), "no new connection may start before bootstrap")
				refreshes.Add(1)
				return &bootstrap.Response{
					AccountTag: creds.AccountTag,
					TunnelID:   creds.TunnelID,
					SNI:        map[string]string{"quic": "ch.example", "http2": "ch.example"},
				}, nil
			})
			cfg, err := client.NewConfig("test", "test", startupFeatures{FeaturesList: []string{features.FeatureTunnelBootstrap}})
			require.NoError(t, err)
			s.config.ClientConfig = cfg
			var rootFetches int
			bootstrapClient.fetchRootCAs = func(context.Context) ([]*x509.Certificate, error) {
				rootFetches++
				return certs[:1], nil
			}
			var bootstrapNotifications int
			var startupTLS map[connection.Protocol]*tls.Config
			startPrechecks := func(result StartupBootstrapResult) {
				bootstrapNotifications++
				startupTLS = result.EdgeTLSConfigs
			}

			require.NoError(t, s.run(ctx, signal.New(make(chan struct{})), startPrechecks))
			require.Equal(t, 1, bootstrapNotifications, "region changes must not republish startup TLS settings")
			require.Equal(t, 1, rootFetches)
			require.Equal(t, 1, startupFetches)
			require.Equal(t, int32(1), refreshes.Load())
			require.Equal(t, int32(2*haConnections), calls.Load(), "expected the original and replacement HA groups")
			require.Equal(t, "ch.example", s.config.EdgeTLSConfigs[connection.QUIC].ServerName)
			require.Equal(t, "quic.startup.example", startupTLS[connection.QUIC].ServerName, "region changes must not rewrite the startup snapshot")
			require.Equal(t, "h2.startup.example", s.config.EdgeTLSConfigs[connection.HTTP2].ServerName)
			require.NotSame(t, base, s.config.EdgeTLSConfigs[connection.QUIC])
			require.Same(t, startupRoots, s.config.EdgeTLSConfigs[connection.QUIC].RootCAs, "region changes retain startup trust")
			require.True(t, s.config.EdgeTLSConfigs[connection.HTTP2].RootCAs.Equal(wantRoots))
			require.Equal(t, "old.example", base.ServerName)
		})
	}
}

func TestLoadEdgeRootCAs(t *testing.T) {
	t.Parallel()
	certs, err := tlsconfig.GetCloudflareRootCA()
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(certs), 2)
	baseRoots := x509.NewCertPool()
	baseRoots.AddCert(certs[0])
	base := &tls.Config{ServerName: "edge.example", RootCAs: baseRoots}
	wantRoots := baseRoots.Clone()
	wantRoots.AddCert(certs[1])

	for _, tc := range []struct {
		name     string
		enabled  bool
		override bool
		quick    bool
		fetch    bool
	}{
		{name: "opted in", enabled: true, fetch: true},
		{name: "default off", enabled: false, fetch: false},
		{name: "manual override", enabled: true, override: true},
		{name: "quick tunnel opted in", enabled: true, quick: true, fetch: true},
		{name: "quick tunnel default off", quick: true},
		{name: "quick tunnel manual override", enabled: true, override: true, quick: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var flags []string
			if tc.enabled {
				flags = []string{features.FeatureTunnelBootstrap}
			}
			cfg, err := client.NewConfig("test", "test", startupFeatures{FeaturesList: flags})
			require.NoError(t, err)
			tunnel := &connection.TunnelProperties{}
			if tc.quick {
				tunnel.QuickTunnelUrl = "https://example.trycloudflare.com"
			}
			var rootRequests, metadataRequests int
			s := &Supervisor{
				config: &TunnelConfig{
					ClientConfig:   cfg,
					NamedTunnel:    tunnel,
					EdgeCAOverride: tc.override,
					EdgeTLSConfigs: map[connection.Protocol]*tls.Config{connection.QUIC: base, connection.HTTP2: base},
				},
				bootstrapClient: stubBootstrapClient{
					fetchMetadata: func(context.Context, connection.Credentials, *client.Config, ...connection.Protocol) (*bootstrap.Response, error) {
						metadataRequests++
						return &bootstrap.Response{SNI: map[string]string{"quic": "quic.new.example", "http2": "http2.new.example"}}, nil
					},
					fetchRootCAs: func(context.Context) ([]*x509.Certificate, error) {
						rootRequests++
						return certs[1:2], nil
					},
				},
			}

			_, err = s.bootstrapAtStartup(t.Context())
			require.NoError(t, err)
			if !tc.enabled {
				require.Zero(t, metadataRequests)
				require.Zero(t, rootRequests)
				require.Same(t, base, s.config.EdgeTLSConfigs[connection.QUIC])
				require.Same(t, base, s.config.EdgeTLSConfigs[connection.HTTP2])
				return
			}
			require.Equal(t, 1, metadataRequests)
			expectedRoots := baseRoots
			if tc.fetch {
				require.Equal(t, 1, rootRequests, "the root CA bundle should be fetched once for all edge protocols")
				expectedRoots = wantRoots
			} else {
				require.Zero(t, rootRequests)
			}
			for protocol, cfg := range s.config.EdgeTLSConfigs {
				require.NotSame(t, base, cfg)
				assert.Equal(t, protocol.String()+".new.example", cfg.ServerName)
				assert.True(t, cfg.RootCAs.Equal(expectedRoots))
			}
			assert.False(t, base.RootCAs.Equal(wantRoots), "original trust pool must not be mutated")
		})
	}
}

func TestStartupRootCAFetchStopsOnGracefulShutdown(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		shutdown := make(chan struct{})
		cfg, err := client.NewConfig("test", "test", startupFeatures{FeaturesList: []string{features.FeatureTunnelBootstrap}})
		require.NoError(t, err)
		s := &Supervisor{
			config:            &TunnelConfig{NamedTunnel: &connection.TunnelProperties{}, ClientConfig: cfg},
			gracefulShutdownC: shutdown,
			bootstrapClient: stubBootstrapClient{
				fetchRootCAs: func(ctx context.Context) ([]*x509.Certificate, error) {
					<-ctx.Done()
					return nil, ctx.Err()
				},
			},
		}

		done := make(chan error, 1)
		notified := false
		startPrechecks := func(StartupBootstrapResult) { notified = true }
		go func() { done <- s.run(t.Context(), nil, startPrechecks) }()
		synctest.Wait()
		close(shutdown)
		require.NoError(t, <-done)
		require.False(t, notified, "shutdown before bootstrap completes must not start pre-checks")
	})
}

func TestRegionChangeShutdownInterruptsBootstrap(t *testing.T) {
	// The restart counter is shared, so check its delta serially.
	for _, graceful := range []bool{false, true} {
		t.Run(fmt.Sprint(graceful), func(t *testing.T) {
			restartsBefore := regionChangeRestartCount(t)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			shutdown := make(chan struct{})
			var starts atomic.Int32
			server := regionChangeTunnelServer(func(_ context.Context, _ uint8, connected *signal.Signal) error {
				starts.Add(1)
				connected.Notify()
				return connection.ErrRegionChanged
			})
			s := newTestSupervisor(t, server)
			s.config.HAConnections = 1
			selector, err := connection.NewProtocolSelector("quic", s.log.Logger())
			require.NoError(t, err)
			s.config.ProtocolSelector = selector
			s.gracefulShutdownC = shutdown
			var requested bool
			setBootstrapFetcher(t, s, func(fetchCtx context.Context, _ connection.Credentials, _ *client.Config, _ ...connection.Protocol) (*bootstrap.Response, error) {
				requested = true
				if graceful {
					close(shutdown)
				} else {
					cancel()
				}
				<-fetchCtx.Done()
				return nil, fetchCtx.Err()
			})
			require.NoError(t, s.runWithRegionChanges(ctx, signal.New(make(chan struct{}))))
			require.True(t, requested, "shutdown must interrupt an active bootstrap request")
			require.Equal(t, int32(1), starts.Load(), "shutdown must prevent starting a replacement group")
			require.InDelta(t, restartsBefore, regionChangeRestartCount(t), 0)
		})
	}
}

func TestRegionChangeRestartInterval(t *testing.T) {
	// The restart counter is shared, so check its delta serially.
	restartsBefore := regionChangeRestartCount(t)

	s := newTestSupervisor(t, nil)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*tunnelRetryDuration)
		defer cancel()
		s.config.NamedTunnel = &connection.TunnelProperties{}
		s.config.HAConnections = 1
		s.bootstrapClient = stubBootstrapClient{fetchMetadata: func(context.Context, connection.Credentials, *client.Config, ...connection.Protocol) (*bootstrap.Response, error) {
			return &bootstrap.Response{SNI: map[string]string{"quic": "edge.example"}}, nil
		}}
		selector, err := connection.NewProtocolSelector("quic", s.log.Logger())
		require.NoError(t, err)
		s.config.ProtocolSelector = selector

		var starts []time.Time
		s.edgeTunnelServer = regionChangeTunnelServer(func(_ context.Context, _ uint8, connected *signal.Signal) error {
			starts = append(starts, time.Now())
			connected.Notify()
			if len(starts) == 3 {
				cancel()
			}
			return connection.ErrRegionChanged
		})

		require.NoError(t, s.runWithRegionChanges(ctx, signal.New(make(chan struct{}))))
		require.Len(t, starts, 3)
		require.Equal(t, starts[0], starts[1], "the first region change must restart without a backoff delay")
		require.Equal(t, tunnelRetryDuration, starts[2].Sub(starts[1]))
	})
	require.InDelta(t, restartsBefore+2, regionChangeRestartCount(t), 0)
}

func regionChangeRestartCount(t *testing.T) float64 {
	t.Helper()
	var metric dto.Metric
	require.NoError(t, regionChangeRestarts.Write(&metric))
	return metric.GetCounter().GetValue()
}

func TestRegionChangeCancellationInterruptsRestartDelay(t *testing.T) {
	t.Parallel()

	s := newTestSupervisor(t, nil)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*tunnelRetryDuration)
		defer cancel()
		s.config.NamedTunnel = &connection.TunnelProperties{}
		s.config.HAConnections = 1
		s.bootstrapClient = stubBootstrapClient{fetchMetadata: func(context.Context, connection.Credentials, *client.Config, ...connection.Protocol) (*bootstrap.Response, error) {
			return &bootstrap.Response{SNI: map[string]string{"quic": "edge.example"}}, nil
		}}
		selector, err := connection.NewProtocolSelector("quic", s.log.Logger())
		require.NoError(t, err)
		s.config.ProtocolSelector = selector

		var starts int
		s.edgeTunnelServer = regionChangeTunnelServer(func(_ context.Context, _ uint8, connected *signal.Signal) error {
			starts++
			connected.Notify()
			return connection.ErrRegionChanged
		})
		done := make(chan error, 1)
		go func() { done <- s.runWithRegionChanges(ctx, signal.New(make(chan struct{}))) }()

		// Let the immediate restart complete and wait for the next restart delay.
		synctest.Wait()
		require.Equal(t, 2, starts)
		stoppedAt := time.Now()
		cancel()

		require.NoError(t, <-done)
		require.ErrorIs(t, ctx.Err(), context.Canceled)
		require.Equal(t, stoppedAt, time.Now(), "cancellation must interrupt the restart delay")
		require.Equal(t, 2, starts, "cancellation must prevent another connection")
	})
}

func TestRegionChangeGracefulShutdownInterruptsRestartDelay(t *testing.T) {
	t.Parallel()

	s := newTestSupervisor(t, nil)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*tunnelRetryDuration)
		defer cancel()
		shutdown := make(chan struct{})
		s.gracefulShutdownC = shutdown
		s.config.NamedTunnel = &connection.TunnelProperties{}
		s.config.HAConnections = 1
		s.bootstrapClient = stubBootstrapClient{fetchMetadata: func(context.Context, connection.Credentials, *client.Config, ...connection.Protocol) (*bootstrap.Response, error) {
			return &bootstrap.Response{SNI: map[string]string{"quic": "edge.example"}}, nil
		}}
		selector, err := connection.NewProtocolSelector("quic", s.log.Logger())
		require.NoError(t, err)
		s.config.ProtocolSelector = selector

		var starts int
		s.edgeTunnelServer = regionChangeTunnelServer(func(_ context.Context, _ uint8, connected *signal.Signal) error {
			starts++
			connected.Notify()
			return connection.ErrRegionChanged
		})
		done := make(chan error, 1)
		go func() { done <- s.runWithRegionChanges(ctx, signal.New(make(chan struct{}))) }()

		// Let the immediate restart complete and wait for the next restart delay.
		synctest.Wait()
		require.Equal(t, 2, starts)
		stoppedAt := time.Now()
		close(shutdown)

		require.NoError(t, <-done)
		require.NoError(t, ctx.Err(), "graceful shutdown must leave the parent context active")
		require.Equal(t, stoppedAt, time.Now(), "graceful shutdown must interrupt the restart delay")
		require.Equal(t, 2, starts, "graceful shutdown must prevent another connection")
	})
}

func TestReconnectAfterServedConnectionCloses(t *testing.T) {
	t.Parallel()

	errEdgeClosed := errors.New("connection with edge closed")
	for _, test := range []struct {
		name          string
		index         uint8
		registers     bool
		servesFor     time.Duration
		wantImmediate bool
	}{
		{"served connection reconnects at once", 1, true, time.Hour, true},
		{"served first connection reconnects at once", 0, true, time.Hour, true},
		{"short-lived connection waits for the backoff", 1, true, time.Second, false},
		{"unregistered connection waits for the backoff", 1, false, time.Hour, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			s := newTestSupervisor(t, nil)
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var closed, restarted time.Time
				var calls atomic.Int32
				s.edgeTunnelServer = regionChangeTunnelServer(func(ctx context.Context, index uint8, connected *signal.Signal) error {
					if index != test.index {
						connected.Notify()
						<-ctx.Done()
						return ctx.Err()
					}
					switch calls.Add(1) {
					case 1:
						if test.registers {
							connected.Notify()
						}
						time.Sleep(test.servesFor)
						closed = time.Now()
						return errEdgeClosed
					default:
						restarted = time.Now()
						cancel()
						return ctx.Err()
					}
				})
				// Channels the supervisor selects on must belong to the bubble, or
				// the fake clock never advances past a connection's lifetime.
				s.tunnelErrors = make(chan tunnelError)
				s.tunnelsConnecting = make(map[int]chan struct{})
				s.config.HAConnections = 2
				selector, err := connection.NewProtocolSelector("http2", s.log.Logger())
				require.NoError(t, err)
				s.config.ProtocolSelector = selector

				require.NoError(t, s.runConnections(ctx, signal.New(make(chan struct{}))))
				require.Equal(t, int32(2), calls.Load(), "the closed connection must be started again")
				if test.wantImmediate {
					require.Equal(t, closed, restarted, "a connection that was serving must reconnect without the shared backoff")
				} else {
					require.Greater(t, restarted.Sub(closed), time.Duration(0), "the reconnect must wait for the shared backoff")
				}
			})
		})
	}
}
