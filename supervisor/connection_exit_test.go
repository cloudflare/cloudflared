package supervisor

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/cloudflare/cloudflared/connection"
	"github.com/cloudflare/cloudflared/retry"
)

func TestClassifyTunnelServeError(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		err  error
		want supervisorAction
	}{
		{"graceful exit", nil, stopConnection},
		{"wrapped region change", &connection.ControlStreamError{Cause: connection.ErrRegionChanged}, restartGroup},
		{"rate-limited registration", &connection.ControlStreamError{Cause: connection.ErrRateLimitExceeded}, stopConnection},
		{"ordinary failure", errors.New("connection lost"), retryConnection},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, classifyTunnelServeError(tc.err))
		})
	}
}

func TestSupervisorActionisRetryable(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	newFallback := func(maxRetries uint) *protocolFallback {
		return &protocolFallback{BackoffHandler: retry.NewBackoff(maxRetries, time.Second, false)}
	}

	require.False(t, stopConnection.isRetryable(ctx, newFallback(1)))
	require.False(t, restartGroup.isRetryable(ctx, newFallback(1)))
	require.True(t, retryConnection.isRetryable(ctx, newFallback(1)))
	require.False(t, retryConnection.isRetryable(ctx, newFallback(0)), "exhausted budget must not retry")

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	require.False(t, retryConnection.isRetryable(cancelled, newFallback(1)), "cancelled context must not retry")
}
