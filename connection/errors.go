package connection

import (
	"context"
	"errors"
	"fmt"

	"github.com/quic-go/quic-go"

	tunnelpogs "github.com/cloudflare/cloudflared/tunnelrpc/pogs"
)

const (
	DuplicateConnectionError = "EDUPCONN"
	// RateLimitExceededRegistrationCode is the code the edge sends in
	// ConnectionError.cause when the tunnel reached its connection limit, like
	// EDUPCONN. It is exported so the edge can emit the exact same value.
	RateLimitExceededRegistrationCode = "RateLimitExceeded"
	// RegionChangeQUICCode tells the connector that the account region changed.
	RegionChangeQUICCode quic.ApplicationErrorCode = 10002
)

var ErrDuplicateConnection = errors.New("already connected to this server, trying another address")

// ErrRateLimitExceeded indicates that the edge rejected registration because the tunnel is at its connection limit.
var ErrRateLimitExceeded = errors.New(RateLimitExceededRegistrationCode + ": tunnel connection limit exceeded; stop another connector or reduce the number of connections before retrying")

// ErrRegionChanged requests a restart of the entire HA connection group.
var ErrRegionChanged = errors.New("account region changed")

// Dial to edge server with quic failed
type EdgeQuicDialError struct {
	Cause error
}

func (e *EdgeQuicDialError) Error() string {
	return "failed to dial to edge with quic: " + e.Cause.Error()
}

func (e *EdgeQuicDialError) Unwrap() error {
	return e.Cause
}

// RegisterTunnel error from server
type ServerRegisterTunnelError struct {
	Cause     error
	Permanent bool
}

func (e ServerRegisterTunnelError) Error() string {
	return e.Cause.Error()
}

func (e ServerRegisterTunnelError) Unwrap() error {
	return e.Cause
}

func serverRegistrationErrorFromRPC(err error) ServerRegisterTunnelError {
	if err.Error() == RateLimitExceededRegistrationCode {
		return ServerRegisterTunnelError{Cause: ErrRateLimitExceeded, Permanent: true}
	}
	// A deadline exceeded at this point is the registration client hitting
	// its own request timeout, not an answer from the edge: the edge never
	// decided anything about this tunnel, so the failure is transient and
	// worth another attempt, as it already is once a connection has
	// registered.
	if errors.Is(err, context.DeadlineExceeded) {
		return ServerRegisterTunnelError{
			Cause:     err,
			Permanent: false,
		}
	}
	if retryable, ok := err.(*tunnelpogs.RetryableError); ok {
		return ServerRegisterTunnelError{
			Cause:     retryable.Unwrap(),
			Permanent: false,
		}
	}
	return ServerRegisterTunnelError{
		Cause:     err,
		Permanent: true,
	}
}

type ControlStreamError struct {
	Cause error
}

var _ error = &ControlStreamError{}

func (e *ControlStreamError) Error() string {
	return fmt.Sprintf("control stream error: %s", e.Cause)
}

func (e *ControlStreamError) Unwrap() error {
	return e.Cause
}

type StreamListenerError struct {
	Cause error
}

var _ error = &StreamListenerError{}

func (e *StreamListenerError) Error() string {
	return fmt.Sprintf("accept stream listener error: %s", e.Cause)
}

func (e *StreamListenerError) Unwrap() error {
	return e.Cause
}

type DatagramManagerError struct {
	Cause error
}

var _ error = &DatagramManagerError{}

func (e *DatagramManagerError) Error() string {
	return fmt.Sprintf("datagram manager error: %s", e.Cause)
}

func (e *DatagramManagerError) Unwrap() error {
	return e.Cause
}
