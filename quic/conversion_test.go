package quic

import (
	"testing"

	"github.com/quic-go/quic-go/qlog"
	"github.com/stretchr/testify/require"
)

func TestQUICPrometheusLabels(t *testing.T) {
	t.Parallel()

	// Use literal expectations so changes to upstream qlog values fail this test.
	for _, tt := range []struct {
		name string
		got  string
		want string
	}{
		{"type/initial", packetTypeString(qlog.PacketTypeInitial), "initial"},
		{"type/handshake", packetTypeString(qlog.PacketTypeHandshake), "handshake"},
		{"type/0RTT", packetTypeString(qlog.PacketType0RTT), "0RTT"},
		{"type/1RTT", packetTypeString(qlog.PacketType1RTT), "1RTT"},
		{"type/retry", packetTypeString(qlog.PacketTypeRetry), "retry"},
		{"type/version negotiation", packetTypeString(qlog.PacketTypeVersionNegotiation), "version_negotiation"},
		{"type/stateless reset", packetTypeString(qlog.PacketTypeStatelessReset), "stateless_reset"},
		{"type/unknown", packetTypeString(qlog.PacketTypeUnknown), "unknown_packet_type"},
		{"type/unrecognized", packetTypeString("future_packet_type"), "unknown_packet_type"},

		{"drop/keys unavailable", packetDropReasonString(qlog.PacketDropKeysUnavailable), "keys_unavailable"},
		{"drop/unknown connection ID", packetDropReasonString(qlog.PacketDropUnknownConnectionID), "unknown_connection_id"},
		{"drop/header parse error", packetDropReasonString(qlog.PacketDropHeaderParseError), "header_parse_error"},
		{"drop/payload decrypt error", packetDropReasonString(qlog.PacketDropPayloadDecryptError), "payload_decrypt_error"},
		{"drop/protocol violation", packetDropReasonString(qlog.PacketDropProtocolViolation), "protocol_violation"},
		{"drop/DoS prevention", packetDropReasonString(qlog.PacketDropDOSPrevention), "dos_prevention"},
		{"drop/unsupported version", packetDropReasonString(qlog.PacketDropUnsupportedVersion), "unsupported_version"},
		{"drop/unexpected packet", packetDropReasonString(qlog.PacketDropUnexpectedPacket), "unexpected_packet"},
		{"drop/unexpected source connection ID", packetDropReasonString(qlog.PacketDropUnexpectedSourceConnectionID), "unexpected_source_connection_id"},
		{"drop/unexpected version", packetDropReasonString(qlog.PacketDropUnexpectedVersion), "unexpected_version"},
		{"drop/duplicate", packetDropReasonString(qlog.PacketDropDuplicate), "duplicate"},
		{"drop/unrecognized", packetDropReasonString("future_drop_reason"), "unknown_reason"},

		{"loss/reordering threshold", packetLossReasonString(qlog.PacketLossReorderingThreshold), "reordering_threshold"},
		{"loss/time threshold", packetLossReasonString(qlog.PacketLossTimeThreshold), "time_threshold"},
		{"loss/unrecognized", packetLossReasonString("future_loss_reason"), "unknown_loss_reason"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, tt.got)
		})
	}
}
