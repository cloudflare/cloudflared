package supervisor

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/cloudflare/cloudflared/connection"
	"github.com/cloudflare/cloudflared/retry"
	"github.com/cloudflare/cloudflared/signal"
)

type connectionGroupTestServer func(context.Context, uint8, *protocolFallback, *signal.Signal) error

func (f connectionGroupTestServer) Serve(ctx context.Context, index uint8, fallback *protocolFallback, connected *signal.Signal) error {
	return f(ctx, index, fallback, connected)
}

type connectionGroupTest struct {
	firstExit     chan struct{}
	secondExit    chan struct{}
	secondRetried chan struct{}
	shutdown      chan struct{}
	done          chan error
	cancel        context.CancelFunc
}

func newConnectionGroupTestSupervisor(t *testing.T) *Supervisor {
	t.Helper()
	s := newTestSupervisor(t, nil)
	selector, err := connection.NewProtocolSelector("quic", s.log.Logger())
	require.NoError(t, err)
	s.config.ProtocolSelector = selector
	s.config.HAConnections = 2
	s.config.Retries = 1
	s.tunnelsConnecting = make(map[int]chan struct{})
	return s
}

// startConnectionGroupTest starts the two-connection fixture with normal retry behavior.
func startConnectionGroupTest(t *testing.T, s *Supervisor) connectionGroupTest {
	t.Helper()
	return startConnectionGroupTestWithFallback(t, s, nil)
}

// startConnectionGroupTestExhaustFallback makes the second connection ineligible for retry.
func startConnectionGroupTestExhaustFallback(t *testing.T, s *Supervisor) connectionGroupTest {
	t.Helper()
	return startConnectionGroupTestWithFallback(t, s, func(fallback *protocolFallback) {
		fallback.BackoffHandler = retry.NewBackoff(0, time.Second, false)
	})
}

// startConnectionGroupTestWithFallback starts the group in the synctest bubble
// and returns once both initial attempts are waiting for the test to release them.
// If provided, configureSecondFallback runs on the second connection's first attempt.
func startConnectionGroupTestWithFallback(t *testing.T, s *Supervisor, configureSecondFallback func(*protocolFallback)) connectionGroupTest {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	g := connectionGroupTest{
		firstExit: make(chan struct{}), secondExit: make(chan struct{}),
		secondRetried: make(chan struct{}), shutdown: make(chan struct{}, 1),
		done: make(chan error, 1), cancel: cancel,
	}

	s.gracefulShutdownC = g.shutdown
	s.tunnelErrors = make(chan tunnelError)
	var attemptedSecond bool
	s.edgeTunnelServer = connectionGroupTestServer(func(ctx context.Context, index uint8, fallback *protocolFallback, connected *signal.Signal) error {
		// The first connection registers successfully and then exits cleanly.
		if index == 0 {
			connected.Notify()
			select {
			case <-g.firstExit:
			case <-ctx.Done():
			}
			return nil
		}

		// Report a retry of the second connection and keep it alive until cancellation.
		if attemptedSecond {
			close(g.secondRetried)
			<-ctx.Done()
			return nil
		}

		// The second connection's initial attempt fails when the test releases it.
		attemptedSecond = true
		if configureSecondFallback != nil {
			configureSecondFallback(fallback)
		}
		select {
		case <-g.secondExit:
		case <-ctx.Done():
		}
		return errors.New("connection failed")
	})

	go func() { g.done <- s.runConnections(ctx, signal.New(make(chan struct{}))) }()
	time.Sleep(registrationInterval)
	synctest.Wait()
	return g
}

func TestConnectionGroupWaitsAfterFallbackExhaustion(t *testing.T) {
	t.Parallel()
	s := newConnectionGroupTestSupervisor(t)
	synctest.Test(t, func(t *testing.T) {
		g := startConnectionGroupTestExhaustFallback(t, s)
		close(g.firstExit)
		synctest.Wait()
		close(g.secondExit)
		synctest.Wait()
		select {
		case err := <-g.done:
			t.Fatalf("expected the group to wait for cancellation, got %v", err)
		default:
		}
		g.cancel()
		require.NoError(t, <-g.done)
	})
}

func TestConnectionGroupStopsRateLimitedConnections(t *testing.T) {
	t.Parallel()
	s := newConnectionGroupTestSupervisor(t)
	synctest.Test(t, func(t *testing.T) {
		s.tunnelErrors = make(chan tunnelError)
		loseFirstConnection := make(chan struct{})
		attempts := make([]int, 2)
		s.edgeTunnelServer = connectionGroupTestServer(func(ctx context.Context, index uint8, _ *protocolFallback, connected *signal.Signal) error {
			attempts[index]++
			if index == 0 {
				connected.Notify()
				select {
				case <-loseFirstConnection:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return connection.ErrRateLimitExceeded
		})
		done := make(chan error, 1)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() { done <- s.runConnections(ctx, signal.New(make(chan struct{}))) }()
		time.Sleep(registrationInterval + 2*tunnelRetryDuration)
		synctest.Wait()
		require.Equal(t, []int{1, 1}, attempts, "only the healthy connection should remain active")
		select {
		case err := <-done:
			t.Fatalf("a rate-limited connection shut down a healthy connection: %v", err)
		default:
		}
		close(loseFirstConnection)
		synctest.Wait()
		select {
		case err := <-done:
			require.ErrorIs(t, err, connection.ErrRateLimitExceeded)
		default:
			t.Fatal("expected the supervisor to exit after the last connection stopped")
		}
	})
}

func TestConnectionGroupExitsGracefullyWithRetryPending(t *testing.T) {
	t.Parallel()
	s := newConnectionGroupTestSupervisor(t)
	synctest.Test(t, func(t *testing.T) {
		g := startConnectionGroupTest(t, s)
		close(g.secondExit)
		synctest.Wait()
		close(g.firstExit)
		synctest.Wait()
		select {
		case err := <-g.done:
			require.NoError(t, err)
		default:
			t.Fatal("expected graceful exit before the pending retry")
		}
	})
}

func TestConnectionGroupRunsPendingRetryDuringShutdown(t *testing.T) {
	t.Parallel()
	s := newConnectionGroupTestSupervisor(t)
	synctest.Test(t, func(t *testing.T) {
		g := startConnectionGroupTest(t, s)
		close(g.secondExit)
		synctest.Wait()
		g.shutdown <- struct{}{}
		synctest.Wait()
		select {
		case <-g.secondRetried:
		case <-time.After(2 * tunnelRetryDuration):
			t.Fatal("expected the pending retry to run during shutdown")
		}
		g.cancel()
		require.NoError(t, <-g.done)
	})
}
