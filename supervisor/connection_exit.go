package supervisor

import (
	"context"
	"errors"
	"strings"

	"github.com/quic-go/quic-go"

	"github.com/cloudflare/cloudflared/connection"
	"github.com/cloudflare/cloudflared/edgediscovery"
)

// The registration RPC supplies the edge's rejection reason as text.
const unauthorizedRegistrationText = "Unauthorized"

// supervisorAction is the policy the supervisor applies when a connection
// attempt ends.
type supervisorAction uint8

const (
	// stopConnection means do not retry this slot. Serve returns nil after a
	// graceful completion (including context cancellation), so there is nothing
	// to reschedule.
	stopConnection supervisorAction = iota
	retryConnection
	restartGroup
)

// classifyTunnelServeError maps the result of TunnelServer.Serve to the
// supervisor's next action. A nil error means the connection completed
// gracefully, so the supervisor stops instead of scheduling a retry.
// ErrRegionChanged requires restarting the entire HA group.
func classifyTunnelServeError(err error) supervisorAction {
	switch {
	case err == nil:
		return stopConnection
	case errors.Is(err, connection.ErrRegionChanged):
		return restartGroup
	default:
		return retryConnection
	}
}

// isRetryable reports whether a connection with this action may be attempted
// again. Only retryConnection is eligible, and only while the protocol fallback
// still has budget: GetMaxBackoffDuration returns ok=false once the retry limit
// is exhausted or ctx is done.
func (a supervisorAction) isRetryable(ctx context.Context, fallback *protocolFallback) bool {
	if a != retryConnection {
		return false
	}
	_, ok := fallback.GetMaxBackoffDuration(ctx)
	return ok
}

// isStartupRetryable reports whether the first tunnel should keep retrying
// during startup for the given error.
func (a supervisorAction) isStartupRetryable(err error, staticEdge bool) bool {
	if a != retryConnection {
		return false
	}
	// Allow time for newly created tunnel credentials to propagate.
	if strings.Contains(err.Error(), unauthorizedRegistrationText) {
		return true
	}
	if registration, ok := errors.AsType[connection.ServerRegisterTunnelError](err); ok {
		return !registration.Permanent
	}
	if _, ok := errors.AsType[edgediscovery.ErrNoAddressesLeft](err); ok {
		return staticEdge
	}
	return isRetryableStartupError(err)
}

func isRetryableStartupError(err error) bool {
	if errors.Is(err, connection.ErrDuplicateConnection) {
		return true
	}
	if _, ok := errors.AsType[*quic.IdleTimeoutError](err); ok {
		return true
	}
	if _, ok := errors.AsType[*quic.ApplicationError](err); ok {
		return true
	}
	if _, ok := errors.AsType[edgediscovery.DialError](err); ok {
		return true
	}
	if _, ok := errors.AsType[*connection.EdgeQuicDialError](err); ok {
		return true
	}
	if _, ok := errors.AsType[*connection.ControlStreamError](err); ok {
		return true
	}
	if _, ok := errors.AsType[*connection.StreamListenerError](err); ok {
		return true
	}
	if _, ok := errors.AsType[*connection.DatagramManagerError](err); ok {
		return true
	}
	return false
}
