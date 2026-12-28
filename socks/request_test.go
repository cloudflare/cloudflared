package socks

import (
	"bytes"
	"encoding/binary"
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func createRequestData(version, command uint8, ip net.IP, port uint16) []byte {
	// set the command
	b := []byte{version, command, 0}

	// append the ip
	if ip.To4() != nil {
		b = append(b, 1)
		b = append(b, ip.To4()...)
	} else {
		b = append(b, 4)
		b = append(b, ip.To16()...)
	}

	// append the port
	p := []byte{0, 0}
	binary.BigEndian.PutUint16(p, port)
	b = append(b, p...)

	return b
}

func createRequest(t *testing.T, version, command uint8, ipStr string, port uint16, shouldFail bool) *Request {
	ip := net.ParseIP(ipStr)
	data := createRequestData(version, command, ip, port)
	reader := bytes.NewReader(data)
	req, err := NewRequest(reader)
	if shouldFail {
		require.Error(t, err)
		return nil
	}
	require.NoError(t, err)
	assert.Equal(t, socks5Version, req.Version, "version doesn't match expectation")
	assert.Equal(t, command, req.Command, "command doesn't match expectation")
	assert.Equal(t, int(port), req.DestAddr.Port, "port doesn't match expectation")
	assert.Equal(t, ipStr, req.DestAddr.IP.String(), "ip doesn't match expectation")

	return req
}

func TestValidConnectRequest(t *testing.T) {
	createRequest(t, socks5Version, connectCommand, "127.0.0.1", 1337, false)
}

func TestValidBindRequest(t *testing.T) {
	createRequest(t, socks5Version, bindCommand, "2001:db8::68", 1337, false)
}

func TestValidAssociateRequest(t *testing.T) {
	createRequest(t, socks5Version, associateCommand, "127.0.0.1", 1234, false)
}

func TestInValidVersionRequest(t *testing.T) {
	createRequest(t, 4, connectCommand, "127.0.0.1", 1337, true)
}

func TestInValidIPRequest(t *testing.T) {
	createRequest(t, 4, connectCommand, "127.0.01", 1337, true)
}

func TestInvalidReservedByteRequest(t *testing.T) {
	t.Parallel()
	data := createRequestData(socks5Version, bindCommand, net.ParseIP("127.0.0.1"), 0)
	data[2] = 1
	_, err := NewRequest(bytes.NewReader(data))
	require.Error(t, err)
}

func TestEmptyFQDNRequest(t *testing.T) {
	t.Parallel()
	data := []byte{socks5Version, bindCommand, 0, fqdnAddress, 0, 0, 0}
	_, err := NewRequest(bytes.NewReader(data))
	require.Error(t, err)
}
