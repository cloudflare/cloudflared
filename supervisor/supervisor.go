package supervisor

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"maps"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/cloudflare/cloudflared/bootstrap"
	"github.com/cloudflare/cloudflared/client"
	"github.com/cloudflare/cloudflared/connection"
	"github.com/cloudflare/cloudflared/edgediscovery"
	"github.com/cloudflare/cloudflared/orchestration"
	v3 "github.com/cloudflare/cloudflared/quic/v3"
	"github.com/cloudflare/cloudflared/retry"
	"github.com/cloudflare/cloudflared/signal"
	"github.com/cloudflare/cloudflared/tunnelstate"
)

const (
	// Waiting time before retrying a failed tunnel connection
	tunnelRetryDuration = time.Second * 10
	// Interval between registering new tunnels
	registrationInterval = time.Second
)

// regionalizedProtocols lists the protocols whose SNIs are refreshed after
// an account region change. Startup bootstrap fetches both QUIC and HTTP/2 SNIs.
var regionalizedProtocols = []connection.Protocol{connection.QUIC}

// Supervisor manages non-declarative tunnels. Establishes TCP connections with the edge, and
// reconnects them if they disconnect.
type Supervisor struct {
	config                  *TunnelConfig
	orchestrator            *orchestration.Orchestrator
	edgeIPs                 *edgediscovery.Edge
	edgeTunnelServer        TunnelServer
	bootstrapClient         bootstrapFetcher
	tunnelErrors            chan tunnelError
	tunnelsConnecting       map[int]chan struct{}
	tunnelsProtocolFallback map[int]*protocolFallback
	// nextConnectedIndex and nextConnectedSignal are used to wait for all
	// currently-connecting tunnels to finish connecting so we can reset backoff timer
	nextConnectedIndex  int
	nextConnectedSignal chan struct{}

	log *ConnAwareLogger

	gracefulShutdownC <-chan struct{}
}

// bootstrapFetcher provides the Worker data needed at startup and after region changes.
type bootstrapFetcher interface {
	FetchMetadata(context.Context, connection.Credentials, *client.Config, ...connection.Protocol) (*bootstrap.Response, error)
	FetchRootCAs(context.Context) ([]*x509.Certificate, error)
}

// StartupBootstrapResult contains a snapshot of the effective edge TLS configs
// and the optional probe SNI. The configs must be treated as read-only.
type StartupBootstrapResult struct {
	ProbeServerName string
	EdgeTLSConfigs  map[connection.Protocol]*tls.Config
}

// StartPrechecksFunc launches startup connectivity pre-checks after successful
// bootstrap and before the first edge connection. It must not block.
type StartPrechecksFunc func(StartupBootstrapResult)

var errEarlyShutdown = errors.New("shutdown started")

type tunnelError struct {
	index int
	err   error
	// served reports whether the connection registered and stayed up for at
	// least tunnelRetryDuration before it ended.
	served bool
}

// NewSupervisor creates a supervisor for the configured tunnel and edge addresses.
func NewSupervisor(config *TunnelConfig, orchestrator *orchestration.Orchestrator, gracefulShutdownC <-chan struct{}) (*Supervisor, error) {
	isStaticEdge := len(config.EdgeAddrs) > 0

	var err error
	var edgeIPs *edgediscovery.Edge
	if isStaticEdge { // static edge addresses
		edgeIPs, err = edgediscovery.StaticEdge(config.Log, config.EdgeAddrs)
	} else {
		edgeIPs, err = edgediscovery.ResolveEdge(config.Log, config.Region, config.EdgeIPVersion)
	}
	if err != nil {
		return nil, err
	}
	// Cap the group size only once. Edge addresses remain assigned across
	// restarts, so AvailableAddrs excludes addresses used by the previous group.
	availableAddrs := edgeIPs.AvailableAddrs()
	if config.HAConnections > availableAddrs {
		config.Log.Info().Msgf("%d HA connections were requested but the maximum available is %d.", config.HAConnections, availableAddrs)
		config.HAConnections = availableAddrs
	}

	tracker := tunnelstate.NewConnTracker(config.Log)
	log := NewConnAwareLogger(config.Log, tracker, config.Observer)

	bootstrapClient, err := bootstrap.NewClientWithBaseURL(config.TunnelAPIURL, config.BootstrapBackoffRetries, log.Logger())
	if err != nil {
		return nil, fmt.Errorf("configure tunnel bootstrap: %w", err)
	}

	edgeAddrHandler := NewIPAddrFallback(config.MaxEdgeAddrRetries)
	edgeBindAddr := config.EdgeBindAddr

	datagramMetrics := v3.NewMetrics(prometheus.DefaultRegisterer)

	sessionManager := v3.NewSessionManager(datagramMetrics, config.Log, config.OriginDialerService, orchestrator.GetFlowLimiter())

	edgeTunnelServer := EdgeTunnelServer{
		config:            config,
		orchestrator:      orchestrator,
		sessionManager:    sessionManager,
		datagramMetrics:   datagramMetrics,
		edgeAddrs:         edgeIPs,
		edgeAddrHandler:   edgeAddrHandler,
		edgeBindAddr:      edgeBindAddr,
		tracker:           tracker,
		gracefulShutdownC: gracefulShutdownC,
		connAwareLogger:   log,
	}

	return &Supervisor{
		config:                  config,
		orchestrator:            orchestrator,
		edgeIPs:                 edgeIPs,
		edgeTunnelServer:        &edgeTunnelServer,
		bootstrapClient:         bootstrapClient,
		tunnelErrors:            make(chan tunnelError),
		tunnelsConnecting:       map[int]chan struct{}{},
		tunnelsProtocolFallback: map[int]*protocolFallback{},
		log:                     log,
		gracefulShutdownC:       gracefulShutdownC,
	}, nil
}

// Run loads edge trust and manages tunnel connections until shutdown.
func (s *Supervisor) Run(
	ctx context.Context,
	connectedSignal *signal.Signal,
) error {
	return s.run(ctx, connectedSignal, nil)
}

func (s *Supervisor) run(ctx context.Context, connectedSignal *signal.Signal, startPrechecks StartPrechecksFunc) error {
	result, err := s.bootstrapAtStartup(ctx)
	if err != nil {
		if errors.Is(err, errEarlyShutdown) {
			return nil
		}
		return err
	}
	if result != nil && startPrechecks != nil {
		startPrechecks(*result)
	}

	if s.config.ICMPRouterServer != nil {
		go func() {
			if err := s.config.ICMPRouterServer.Serve(ctx); err != nil && ctx.Err() == nil {
				s.log.Logger().Err(err).Msg("icmp router terminated")
			}
		}()
	}

	// Setup DNS Resolver refresh
	go s.config.OriginDNSService.StartRefreshLoop(ctx)

	return s.runWithRegionChanges(ctx, connectedSignal)
}

// bootstrapAtStartup loads edge trust and both SNIs before any edge connection.
func (s *Supervisor) bootstrapAtStartup(ctx context.Context) (*StartupBootstrapResult, error) {
	if !s.config.ShouldBootstrap() {
		return nil, nil
	}
	if !s.config.EdgeCAOverride {
		if err := s.loadEdgeRootCAs(ctx); err != nil {
			return nil, err
		}
	}
	// The Worker is authoritative for both SNIs, so wait for a valid response.
	metadata, err := s.refreshBootstrap(ctx, connection.ProtocolList...)
	if err != nil {
		return nil, fmt.Errorf("fetch startup bootstrap metadata: %w", err)
	}
	return &StartupBootstrapResult{
		ProbeServerName: metadata.SNI[bootstrap.ProbeSNIKey],
		EdgeTLSConfigs:  maps.Clone(s.config.EdgeTLSConfigs),
	}, nil
}

// runWithRegionChanges runs the tunnel connections until shutdown. On an account
// region change, it waits for all connections to stop and refreshes bootstrap
// metadata before reconnecting.
func (s *Supervisor) runWithRegionChanges(ctx context.Context, connectedSignal *signal.Signal) error {
	var nextRegionChange time.Time
	for {
		err := s.runConnections(ctx, connectedSignal)
		if ctx.Err() != nil {
			return nil
		}
		if !errors.Is(err, connection.ErrRegionChanged) {
			return err
		}
		// Handle the first change immediately, but rate-limit repeated changes.
		// The old HA group is already drained while we wait.
		select {
		case <-ctx.Done():
			return nil
		case <-s.gracefulShutdownC:
			return nil
		case <-time.After(time.Until(nextRegionChange)):
		}
		nextRegionChange = time.Now().Add(tunnelRetryDuration)
		s.log.Logger().Info().Msg("Account region changed; restarting tunnel connections")

		// Region-change refresh only applies to QUIC. Preserve the HTTP/2
		// SNI from startup until the full refresh is implemented (TUN-11529).
		if _, err := s.refreshBootstrap(ctx, regionalizedProtocols...); err != nil {
			if errors.Is(err, errEarlyShutdown) || ctx.Err() != nil {
				return nil
			}
			return err
		}

		// runConnections has drained the old group, so no connection goroutine
		// can still use this map or notify the previous group's signal.
		s.tunnelsConnecting = make(map[int]chan struct{})
		s.nextConnectedSignal = nil

		select {
		case <-ctx.Done():
			return nil
		case <-s.gracefulShutdownC:
			return nil
		default:
		}
		regionChangeRestarts.Inc()
	}
}

// refreshBootstrap replaces TLS configs before the first connection group or
// after the previous group has drained. Reconnects reuse those configs.
func (s *Supervisor) refreshBootstrap(ctx context.Context, protocols ...connection.Protocol) (*bootstrap.Response, error) {
	ctx, cancel := s.bootstrapContext(ctx)
	defer cancel()

	result, err := s.bootstrapClient.FetchMetadata(ctx, s.config.NamedTunnel.Credentials, s.config.ClientConfig, protocols...)
	if ctx.Err() != nil {
		return nil, errEarlyShutdown
	}
	if err != nil {
		return nil, err
	}
	for _, protocol := range protocols {
		config, ok := s.config.EdgeTLSConfigs[protocol]
		serverName := result.SNI[protocol.String()]
		if !ok || serverName == "" {
			continue
		}

		clone := config.Clone()
		clone.ServerName = serverName
		s.config.EdgeTLSConfigs[protocol] = clone
	}
	return result, nil
}

// loadEdgeRootCAs runs once before the HA group starts. The bundle is shared
// across accounts in the realm, so region-change SNI refreshes retain it.
func (s *Supervisor) loadEdgeRootCAs(ctx context.Context) error {
	config := s.config

	ctx, cancel := s.bootstrapContext(ctx)
	defer cancel()
	certs, err := s.bootstrapClient.FetchRootCAs(ctx)
	if ctx.Err() != nil {
		return errEarlyShutdown
	}
	if err != nil {
		return err
	}

	configs := make(map[connection.Protocol]*tls.Config, len(config.EdgeTLSConfigs))
	for protocol, base := range config.EdgeTLSConfigs {
		roots := base.RootCAs
		if roots == nil {
			roots, err = x509.SystemCertPool()
			if err != nil {
				return fmt.Errorf("load system roots for %s: %w", protocol, err)
			}
		} else {
			roots = roots.Clone()
		}
		for _, cert := range certs {
			roots.AddCert(cert)
		}
		// A base config can be shared across protocols. Replace its pool on a copy.
		cloned := base.Clone()
		cloned.RootCAs = roots
		configs[protocol] = cloned
	}
	config.EdgeTLSConfigs = configs
	return nil
}

// bootstrapContext cancels bootstrap requests on graceful shutdown as well as
// when the caller's context ends.
func (s *Supervisor) bootstrapContext(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		select {
		case <-s.gracefulShutdownC:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, func() {
		cancel()
		<-done
	}
}

// runConnections owns one HA connection group. Every exit cancels and drains
// that group before the supervisor can refresh configuration or start another.
func (s *Supervisor) runConnections(ctx context.Context, connectedSignal *signal.Signal) error {
	ctx, cancel := context.WithCancel(ctx)
	tunnelsActive := 0
	defer func() {
		cancel()
		// Each started tunnel sends one result before exiting. Wait for all
		// outstanding results before reusing connection state in the next group.
		for ; tunnelsActive > 0; tunnelsActive-- {
			<-s.tunnelErrors
		}
	}()
	var err error
	tunnelsActive, err = s.initialize(ctx, connectedSignal)
	if err != nil {
		if err == errEarlyShutdown {
			return nil
		}
		s.log.Logger().Error().Err(err).Msg("initial tunnel connection failed")
		return err
	}
	var tunnelsWaiting []int

	backoff := retry.NewBackoff(s.config.Retries, tunnelRetryDuration, true)
	var backoffTimer <-chan time.Time

	shuttingDown := false
	for {
		select {
		// Context cancelled
		case <-ctx.Done():
			return nil
		// startTunnel completed with a response
		// (note that this may also be caused by context cancellation)
		case tunnelError := <-s.tunnelErrors:
			tunnelsActive--
			action := classifyTunnelServeError(tunnelError.err)
			if !shuttingDown && action == restartGroup {
				// The deferred cleanup drains the entire group. The outer loop
				// handles the restart instead of retrying this connection alone.
				return connection.ErrRegionChanged
			}
			s.log.ConnAwareLogger().Err(tunnelError.err).Int(connection.LogFieldConnIndex, tunnelError.index).Msg("Connection terminated")

			// A clean exit or shutdown never retries this slot; the group ends
			// only once no other connection is still live.
			if shuttingDown || tunnelError.err == nil {
				if tunnelsActive == 0 {
					s.log.ConnAwareLogger().Msg("no more connections active and exiting")
					return nil
				}
				continue
			}

			if action == stopConnection {
				s.waitForNextTunnel(tunnelError.index)
				if tunnelsActive == 0 && len(tunnelsWaiting) == 0 {
					return tunnelError.err
				}
				continue
			}

			// restartGroup was handled above, so isRetryable only admits
			// retryable exits that still have backoff budget left.
			if !action.isRetryable(ctx, s.tunnelsProtocolFallback[tunnelError.index]) {
				continue
			}
			if tunnelError.served {
				// The edge keeps routing requests to this connection until it registers
				// again, so reconnect a connection that was serving right away. Serve has
				// already waited its per-connection backoff, and a reconnect that fails
				// before registering goes through the shared backoff below.
				go s.startTunnel(ctx, tunnelError.index, s.newConnectedTunnelSignal(tunnelError.index))
				tunnelsActive++
				continue
			}
			tunnelsWaiting = append(tunnelsWaiting, tunnelError.index)
			s.waitForNextTunnel(tunnelError.index)

			if backoffTimer == nil {
				backoffTimer = backoff.BackoffTimer()
			}
		// Backoff was set and its timer expired
		case <-backoffTimer:
			backoffTimer = nil
			for _, index := range tunnelsWaiting {
				go s.startTunnel(ctx, index, s.newConnectedTunnelSignal(index))
			}
			tunnelsActive += len(tunnelsWaiting)
			tunnelsWaiting = nil
		// Tunnel successfully connected
		case <-s.nextConnectedSignal:
			if !s.waitForNextTunnel(s.nextConnectedIndex) && len(tunnelsWaiting) == 0 {
				// No more tunnels outstanding, clear backoff timer
				backoff.SetGracePeriod()
			}
		case <-s.gracefulShutdownC:
			shuttingDown = true
		}
	}
}

// initialize connects the first tunnel, then starts the remaining HA connections.
// It returns the number of active tunnels still to be drained and any initialization error.
//
// Graceful shutdown leaves ctx active, so both the first-connection wait and HA
// registration delays must also watch gracefulShutdownC. This matters on initial
// startup and when a region change sends us through initialization again: the
// runConnections shutdown loop is not running yet. Returning errEarlyShutdown
// lets runConnections cancel and drain the started tunnels without waiting for
// initialization to finish or starting the remaining HA connections.
func (s *Supervisor) initialize(
	ctx context.Context,
	connectedSignal *signal.Signal,
) (int, error) {
	s.tunnelsProtocolFallback[0] = &protocolFallback{
		retry.NewBackoff(s.config.Retries, retry.DefaultBaseTime, true),
		s.config.ProtocolSelector.Current(),
		false,
	}

	// Each group must await its own first connection, even if the daemon's
	// one-time connected signal was already notified by an earlier group.
	firstConnected := signal.New(make(chan struct{}))
	go s.startFirstTunnel(ctx, firstConnected)

	// Wait for response from first tunnel before proceeding to attempt other HA edge tunnels
	select {
	case <-ctx.Done():
		return 1, ctx.Err()
	case tunnelError := <-s.tunnelErrors:
		// The first tunnel's result was already consumed, so nothing remains to drain.
		return 0, tunnelError.err
	case <-s.gracefulShutdownC:
		return 1, errEarlyShutdown
	case <-firstConnected.Wait():
		connectedSignal.Notify()
	}

	// At least one successful connection, so start the rest
	active := 1
	for i := 1; i < s.config.HAConnections; i++ {
		s.tunnelsProtocolFallback[i] = &protocolFallback{
			retry.NewBackoff(s.config.Retries, retry.DefaultBaseTime, true),
			// Set the protocol we know the first tunnel connected with.
			s.tunnelsProtocolFallback[0].protocol,
			false,
		}
		go s.startTunnel(ctx, i, s.newConnectedTunnelSignal(i))
		active++
		select {
		case <-ctx.Done():
			return active, ctx.Err()
		case <-s.gracefulShutdownC:
			return active, errEarlyShutdown
		case <-time.After(registrationInterval):
		}
	}
	return active, nil
}

// startTunnel starts the first tunnel connection. The resulting error will be sent on
// s.tunnelErrors. It will send a signal via connectedSignal if registration succeed
func (s *Supervisor) startFirstTunnel(
	ctx context.Context,
	connectedSignal *signal.Signal,
) {
	var err error
	var started time.Time
	const firstConnIndex = 0
	isStaticEdge := len(s.config.EdgeAddrs) > 0
	defer func() {
		s.tunnelErrors <- tunnelError{index: firstConnIndex, err: err, served: served(connectedSignal, started)}
	}()

	// Read the fallback before the first connection can register: initialize
	// adds the other connections' entries to the map once it has.
	protocolFallback := s.tunnelsProtocolFallback[firstConnIndex]

	// If the first tunnel disconnects, keep restarting it.
	for {
		started = time.Now()
		err = s.edgeTunnelServer.Serve(ctx, firstConnIndex, protocolFallback, connectedSignal)
		action := classifyTunnelServeError(err)
		if !action.isRetryable(ctx, protocolFallback) || !action.isStartupRetryable(err, isStaticEdge) {
			return
		}
	}
}

// startTunnel starts a new tunnel connection. The resulting error will be sent on
// s.tunnelError as this is expected to run in a goroutine.
func (s *Supervisor) startTunnel(
	ctx context.Context,
	index int,
	connectedSignal *signal.Signal,
) {
	started := time.Now()
	// nolint: gosec
	err := s.edgeTunnelServer.Serve(ctx, uint8(index), s.tunnelsProtocolFallback[index], connectedSignal)
	s.tunnelErrors <- tunnelError{index: index, err: err, served: served(connectedSignal, started)}
}

// served reports whether a connection started at started registered and lasted
// at least tunnelRetryDuration. This limits immediate reconnects of a connection
// to one per tunnelRetryDuration, as with region changes.
func served(connectedSignal *signal.Signal, started time.Time) bool {
	select {
	case <-connectedSignal.Wait():
		return time.Since(started) >= tunnelRetryDuration
	default:
		return false
	}
}

func (s *Supervisor) newConnectedTunnelSignal(index int) *signal.Signal {
	sig := make(chan struct{})
	s.tunnelsConnecting[index] = sig
	s.nextConnectedSignal = sig
	s.nextConnectedIndex = index
	return signal.New(sig)
}

func (s *Supervisor) waitForNextTunnel(index int) bool {
	delete(s.tunnelsConnecting, index)
	s.nextConnectedSignal = nil
	for k, v := range s.tunnelsConnecting {
		s.nextConnectedIndex = k
		s.nextConnectedSignal = v
		return true
	}
	return false
}
