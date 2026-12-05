package connection

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/cloudflare/cloudflared/tunnelrpc"
	"github.com/cloudflare/cloudflared/tunnelrpc/pogs"
	"github.com/cloudflare/cloudflared/tunnelrpc/proto"
)

func TestServerRegistrationErrorFromRPCDeadlineHandling(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		err           error
		wantPermanent bool
	}{
		{
			name:          "local registration deadline is not permanent",
			err:           context.DeadlineExceeded,
			wantPermanent: false,
		},
		{
			name:          "wrapped local registration deadline is not permanent",
			err:           fmt.Errorf("register connection: %w", context.DeadlineExceeded),
			wantPermanent: false,
		},
		{
			name:          "context canceled stays permanent",
			err:           context.Canceled,
			wantPermanent: true,
		},
		{
			name:          "server rejection stays permanent",
			err:           errors.New("Unauthorized: bad secret"),
			wantPermanent: true,
		},
		{
			name:          "rate limit stays permanent",
			err:           errors.New(RateLimitExceededRegistrationCode),
			wantPermanent: true,
		},
		{
			name:          "server retryable error is not permanent",
			err:           pogs.RetryErrorAfter(errors.New("try again later"), time.Second),
			wantPermanent: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := serverRegistrationErrorFromRPC(tc.err)
			assert.Equal(t, tc.wantPermanent, got.Permanent)
		})
	}

	rateLimited := serverRegistrationErrorFromRPC(errors.New(RateLimitExceededRegistrationCode))
	require.ErrorIs(t, rateLimited, ErrRateLimitExceeded)
}

// wedgedRegistrationServer answers the capnp bootstrap but never answers a
// RegisterConnection call: the call stays in flight until the caller gives
// up, like an edge that accepted the stream and then stopped responding.
type wedgedRegistrationServer struct{}

func (wedgedRegistrationServer) RegisterConnection(call proto.RegistrationServer_registerConnection) error {
	<-call.Ctx.Done()
	return call.Ctx.Err()
}

func (wedgedRegistrationServer) RegisterTunnel(proto.TunnelServer_registerTunnel) error {
	return errors.New("not implemented")
}

func (wedgedRegistrationServer) GetServerInfo(proto.TunnelServer_getServerInfo) error {
	return errors.New("not implemented")
}

func (wedgedRegistrationServer) UnregisterTunnel(proto.TunnelServer_unregisterTunnel) error {
	return errors.New("not implemented")
}

func (wedgedRegistrationServer) ObsoleteDeclarativeTunnelConnect(proto.TunnelServer_obsoleteDeclarativeTunnelConnect) error {
	return errors.New("not implemented")
}

func (wedgedRegistrationServer) Authenticate(proto.TunnelServer_authenticate) error {
	return errors.New("not implemented")
}

func (wedgedRegistrationServer) ReconnectTunnel(proto.TunnelServer_reconnectTunnel) error {
	return errors.New("not implemented")
}

func (wedgedRegistrationServer) UnregisterConnection(proto.RegistrationServer_unregisterConnection) error {
	return errors.New("not implemented")
}

func (wedgedRegistrationServer) UpdateLocalConfiguration(proto.RegistrationServer_updateLocalConfiguration) error {
	return errors.New("not implemented")
}

// TestControlStreamRegistrationTimeoutClassification drives the real
// registration client (tunnelrpc.NewRegistrationClient) against a capnp peer
// whose RegisterConnection never answers, so the call only returns when the
// client request timeout expires. The error ServeControlStream hands back
// must keep context.DeadlineExceeded reachable through the chain and must
// not classify the local timeout as a permanent registration failure.
func TestControlStreamRegistrationTimeoutClassification(t *testing.T) {
	t.Parallel()

	clientStream, peerStream := net.Pipe()
	serverConn := tunnelrpc.NewServerConn(
		tunnelrpc.SafeTransport(peerStream),
		proto.TunnelServer_ServerToClient(wedgedRegistrationServer{}).Client,
	)
	defer serverConn.Close()

	controlStream := NewControlStream(
		NewObserver(&log),
		mockConnectedFuse{},
		&TunnelProperties{},
		0,
		nil,
		tunnelrpc.NewRegistrationClient,
		100*time.Millisecond,
		nil,
		0,
		QUIC,
	)

	err := controlStream.ServeControlStream(t.Context(), clientStream, &pogs.ConnectionOptions{}, nil)
	require.Error(t, err)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	var registrationErr ServerRegisterTunnelError
	require.ErrorAs(t, err, &registrationErr)
	assert.False(t, registrationErr.Permanent, "a local registration timeout must be retryable at startup")
}
