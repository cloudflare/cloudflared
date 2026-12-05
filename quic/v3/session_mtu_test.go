package v3_test

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	v3 "github.com/cloudflare/cloudflared/quic/v3"
)

func TestSessionRead_ContinuesAfterQUICDatagramTooLarge(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	origin, server := net.Pipe()
	defer func() { _ = server.Close() }()
	deadline, _ := ctx.Deadline()
	require.NoError(t, server.SetWriteDeadline(deadline))
	eyeball := &sizeLimitedEyeball{newMockEyeball()}
	metrics := &recordedUDPDrop{reasons: make(chan v3.DroppedReason, 2)}
	log := zerolog.Nop()
	session := v3.NewSession(testRequestID, time.Minute, origin, testOriginAddr, testLocalAddr, eyeball, metrics, &log)
	defer func() { _ = session.Close() }()
	done := make(chan error, 1)
	go func() { done <- session.Serve(ctx) }()

	// The origin packet fits the application limit, but the v3 header pushes it over the QUIC limit.
	_, err := server.Write(makePayload(1184))
	require.NoError(t, err)
	select {
	case reason := <-metrics.reasons:
		require.Equal(t, v3.DroppedDatagramTooLarge, reason)
	case err := <-done:
		t.Fatalf("oversized datagram closed the session: %v", err)
	case <-ctx.Done():
		t.Fatal("oversized datagram was not counted")
	}

	payload := []byte("next packet")
	_, err = server.Write(payload)
	require.NoError(t, err)
	select {
	case datagram := <-eyeball.recvData:
		want := make([]byte, v3.DatagramPayloadHeaderLen+len(payload))
		require.NoError(t, v3.MarshalPayloadHeaderTo(testRequestID, want))
		copy(want[v3.DatagramPayloadHeaderLen:], payload)
		require.Equal(t, want, datagram)
	case err := <-done:
		t.Fatalf("session closed before delivering the next datagram: %v", err)
	case <-ctx.Done():
		t.Fatal("next datagram was not delivered")
	}
}

type sizeLimitedEyeball struct{ mockEyeball }

func (e *sizeLimitedEyeball) SendUDPSessionDatagram(datagram []byte) error {
	const maxSize = 1200
	if len(datagram) > maxSize {
		return &quic.DatagramTooLargeError{MaxDatagramPayloadSize: maxSize}
	}
	return e.mockEyeball.SendUDPSessionDatagram(datagram)
}

type recordedUDPDrop struct {
	noopMetrics
	reasons chan v3.DroppedReason
}

func (m *recordedUDPDrop) DroppedUDPDatagram(_ uint8, reason v3.DroppedReason) {
	m.reasons <- reason
}
