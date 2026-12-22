package socks

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestParseUDPRequest(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		destination *AddrSpec
	}{
		{
			name:        "IPv4",
			destination: &AddrSpec{IP: net.ParseIP("192.0.2.10").To4(), Port: 5353},
		},
		{
			name:        "IPv6",
			destination: &AddrSpec{IP: net.ParseIP("2001:db8::10"), Port: 5353},
		},
		{
			name:        "FQDN",
			destination: &AddrSpec{FQDN: "example.test", Port: 5353},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			payload := []byte("datagram payload")
			packet, err := encodeUDPRequest(test.destination, payload)
			require.NoError(t, err)

			destination, gotPayload, err := parseUDPRequest(packet)
			require.NoError(t, err)
			require.Equal(t, test.destination, destination)
			require.Equal(t, payload, gotPayload)
		})
	}
}

func TestParseUDPRequestRejectsInvalidPackets(t *testing.T) {
	t.Parallel()

	tests := map[string][]byte{
		"short header":         {0, 0, 0},
		"non-zero reserved":    {1, 0, 0, ipv4Address},
		"fragmented":           {0, 0, 1, ipv4Address},
		"unknown address type": {0, 0, 0, 2},
		"truncated IPv4":       {0, 0, 0, ipv4Address, 127, 0, 0},
		"empty FQDN":           {0, 0, 0, fqdnAddress, 0, 0, 53},
	}

	for name, packet := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, _, err := parseUDPRequest(packet)
			require.Error(t, err)
		})
	}
}

func TestUDPAssociateForwardsIPv4DatagramsAndClosesWithControl(t *testing.T) {
	t.Parallel()
	testUDPAssociate(t, "tcp4", "udp4", "127.0.0.1", net.ParseIP("127.0.0.1"))
}

func TestUDPAssociateForwardsIPv6Datagrams(t *testing.T) {
	t.Parallel()
	testUDPAssociate(t, "tcp6", "udp6", "::1", net.ParseIP("::1"))
}

func testUDPAssociate(t *testing.T, tcpNetwork, udpNetwork, loopback string, loopbackIP net.IP) {
	t.Helper()
	controlClient, controlServer, req, err := openControlRequest(t, tcpNetwork, loopback, associateCommand, net.IPv4(0, 0, 0, 0).To4(), 0)
	if err != nil {
		t.Skipf("network %s is unavailable: %v", tcpNetwork, err)
	}
	echo, err := net.ListenUDP(udpNetwork, &net.UDPAddr{IP: loopbackIP})
	require.NoError(t, err)
	deferClose(t, echo)
	echoResult := make(chan []byte, 2)
	go func() {
		buffer := make([]byte, 1024)
		for {
			n, client, err := echo.ReadFromUDP(buffer)
			if err != nil {
				return
			}
			echoResult <- append([]byte(nil), buffer[:n]...)
			if _, err := echo.WriteToUDP(append([]byte("reply:"), buffer[:n]...), client); err != nil {
				return
			}
		}
	}()

	handler := NewRequestHandler(NewNetDialer(), nil)
	done := make(chan error, 1)
	go func() {
		done <- handler.Handle(req, controlServer)
	}()

	reply, relayAddr := readSocksReply(t, controlClient)
	require.Equal(t, successReply, reply)
	require.NotNil(t, relayAddr.IP)
	require.False(t, relayAddr.IP.IsUnspecified())
	require.NotZero(t, relayAddr.Port)

	clientUDP, err := net.ListenUDP(udpNetwork, &net.UDPAddr{IP: loopbackIP})
	require.NoError(t, err)
	deferClose(t, clientUDP)

	require.NoError(t, clientUDP.SetDeadline(time.Now().Add(2*time.Second)))
	packet, err := encodeUDPRequest(&AddrSpec{IP: echo.LocalAddr().(*net.UDPAddr).IP, Port: echo.LocalAddr().(*net.UDPAddr).Port}, []byte("request"))
	require.NoError(t, err)

	relayUDPAddr := &net.UDPAddr{IP: relayAddr.IP, Port: relayAddr.Port}
	if _, err := clientUDP.WriteToUDP(packet, relayUDPAddr); err != nil {
		t.Skipf("relay address %s is not reachable: %v", relayUDPAddr, err)
	}
	require.Equal(t, []byte("request"), <-echoResult)

	buffer := make([]byte, 1024)
	n, _, err := clientUDP.ReadFromUDP(buffer)
	require.NoError(t, err)
	source, payload, err := parseUDPRequest(buffer[:n])
	require.NoError(t, err)
	require.True(t, source.IP.Equal(echo.LocalAddr().(*net.UDPAddr).IP))
	require.Equal(t, echo.LocalAddr().(*net.UDPAddr).Port, source.Port)
	require.Equal(t, []byte("reply:request"), payload)

	require.NoError(t, controlClient.Close())
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("UDP association did not stop when the control connection closed")
	}

	rebound, err := net.ListenUDP(udpNetwork, relayUDPAddr)
	require.NoError(t, err, "UDP relay socket must be released")
	require.NoError(t, rebound.Close())
}

func TestUDPAssociateDropsFragmentedAndMalformedPackets(t *testing.T) {
	t.Parallel()
	controlClient, controlServer, req, err := openControlRequest(t, "tcp4", "127.0.0.1", associateCommand, net.IPv4(0, 0, 0, 0).To4(), 0)
	require.NoError(t, err)
	echo, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	deferClose(t, echo)
	echoReceived := make(chan []byte, 4)
	go func() {
		buffer := make([]byte, 1024)
		for {
			n, _, err := echo.ReadFromUDP(buffer)
			if err != nil {
				return
			}
			echoReceived <- append([]byte(nil), buffer[:n]...)
		}
	}()

	handler := NewRequestHandler(NewNetDialer(), nil)
	done := make(chan error, 1)
	go func() {
		done <- handler.Handle(req, controlServer)
	}()
	reply, relayAddr := readSocksReply(t, controlClient)
	require.Equal(t, successReply, reply)

	clientUDP, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	deferClose(t, clientUDP)
	relayUDPAddr := &net.UDPAddr{IP: relayAddr.IP, Port: relayAddr.Port}
	validPacket, err := encodeUDPRequest(&AddrSpec{IP: echo.LocalAddr().(*net.UDPAddr).IP, Port: echo.LocalAddr().(*net.UDPAddr).Port}, []byte("valid"))
	require.NoError(t, err)
	fragmented := append([]byte(nil), validPacket...)
	fragmented[2] = 1
	_, err = clientUDP.WriteToUDP(fragmented, relayUDPAddr)
	require.NoError(t, err)
	_, err = clientUDP.WriteToUDP([]byte{1, 0, 0, ipv4Address}, relayUDPAddr)
	require.NoError(t, err)

	select {
	case got := <-echoReceived:
		t.Fatalf("invalid UDP packet was forwarded: %q", got)
	case <-time.After(100 * time.Millisecond):
	}

	_, err = clientUDP.WriteToUDP(validPacket, relayUDPAddr)
	require.NoError(t, err)
	select {
	case got := <-echoReceived:
		require.Equal(t, []byte("valid"), got)
	case <-time.After(2 * time.Second):
		t.Fatal("valid UDP packet was not forwarded")
	}

	require.NoError(t, controlClient.Close())
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("UDP association did not stop")
	}
}

func TestBindAcceptsMatchingPeerAndRelaysData(t *testing.T) {
	t.Parallel()
	controlClient, controlServer, req, err := openControlRequest(t, "tcp4", "127.0.0.1", bindCommand, net.IPv4(0, 0, 0, 0).To4(), 0)
	require.NoError(t, err)
	handler := NewRequestHandler(NewNetDialer(), nil)
	done := make(chan error, 1)
	go func() {
		done <- handler.Handle(req, controlServer)
	}()

	firstReply, bindAddr := readSocksReply(t, controlClient)
	require.Equal(t, successReply, firstReply)
	require.NotNil(t, bindAddr.IP)
	require.NotZero(t, bindAddr.Port)

	peer, err := net.Dial("tcp4", bindAddr.Address())
	require.NoError(t, err)
	deferClose(t, peer)

	secondReply, peerAddr := readSocksReply(t, controlClient)
	require.Equal(t, successReply, secondReply)
	require.True(t, peerAddr.IP.Equal(net.ParseIP("127.0.0.1")))
	require.Equal(t, peer.LocalAddr().(*net.TCPAddr).Port, peerAddr.Port)

	_, err = peer.Write([]byte("from peer"))
	require.NoError(t, err)
	got := make([]byte, len("from peer"))
	_, err = io.ReadFull(controlClient, got)
	require.NoError(t, err)
	require.Equal(t, "from peer", string(got))

	_, err = controlClient.Write([]byte("from client"))
	require.NoError(t, err)
	got = make([]byte, len("from client"))
	_, err = io.ReadFull(peer, got)
	require.NoError(t, err)
	require.Equal(t, "from client", string(got))

	require.NoError(t, peer.Close())
	require.NoError(t, controlClient.Close())
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("BIND relay did not stop after the control connection closed")
	}
}

func TestBindRejectsPeersWithWrongIPOrPort(t *testing.T) {
	t.Parallel()
	portReservation, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 2)})
	require.NoError(t, err)
	expectedPort := portReservation.LocalAddr().(*net.UDPAddr).Port
	require.NoError(t, portReservation.Close())
	expectedPortUint16, err := portToUint16(expectedPort)
	require.NoError(t, err)

	controlClient, controlServer, req, err := openControlRequest(t, "tcp4", "127.0.0.1", bindCommand, net.ParseIP("127.0.0.2").To4(), expectedPortUint16)
	require.NoError(t, err)
	handler := NewRequestHandler(NewNetDialer(), nil)
	done := make(chan error, 1)
	go func() {
		done <- handler.Handle(req, controlServer)
	}()
	firstReply, bindAddr := readSocksReply(t, controlClient)
	require.Equal(t, successReply, firstReply)

	dialPeer := func(sourceIP net.IP, sourcePort int) net.Conn {
		t.Helper()
		dialer := net.Dialer{LocalAddr: &net.TCPAddr{IP: sourceIP, Port: sourcePort}}
		peer, err := dialer.Dial("tcp4", bindAddr.Address())
		require.NoError(t, err)
		return peer
	}

	wrongIP := dialPeer(net.ParseIP("127.0.0.1"), 0)
	require.NoError(t, wrongIP.Close())
	requireNoSocksReply(t, controlClient)

	wrongPort := dialPeer(net.ParseIP("127.0.0.2"), 0)
	require.NotEqual(t, expectedPort, wrongPort.LocalAddr().(*net.TCPAddr).Port)
	require.NoError(t, wrongPort.Close())
	requireNoSocksReply(t, controlClient)

	peer := dialPeer(net.ParseIP("127.0.0.2"), expectedPort)
	deferClose(t, peer)
	secondReply, peerAddr := readSocksReply(t, controlClient)
	require.Equal(t, successReply, secondReply)
	require.True(t, peerAddr.IP.Equal(net.ParseIP("127.0.0.2")))
	require.Equal(t, expectedPort, peerAddr.Port)

	require.NoError(t, peer.Close())
	require.NoError(t, controlClient.Close())
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("BIND relay did not stop")
	}
}

func TestBindTimesOutAndReleasesListener(t *testing.T) {
	t.Parallel()
	controlClient, controlServer, req, err := openControlRequest(t, "tcp4", "127.0.0.1", bindCommand, net.IPv4(0, 0, 0, 0).To4(), 0)
	require.NoError(t, err)
	handler := NewRequestHandler(NewNetDialer(), nil).(*StandardRequestHandler)
	handler.bindTimeout = 100 * time.Millisecond
	done := make(chan error, 1)
	go func() {
		done <- handler.Handle(req, controlServer)
	}()

	firstReply, bindAddr := readSocksReply(t, controlClient)
	require.Equal(t, successReply, firstReply)
	secondReply, _ := readSocksReply(t, controlClient)
	require.Equal(t, hostUnreachable, secondReply)
	require.ErrorIs(t, <-done, errBindTimeout)

	listener, err := net.Listen("tcp4", bindAddr.Address())
	require.NoError(t, err, "BIND listener must be released after timeout")
	deferClose(t, listener)
	require.NoError(t, listener.Close())
}

func openControlRequest(t *testing.T, network, listenHost string, command uint8, destinationIP net.IP, port uint16) (net.Conn, net.Conn, *Request, error) {
	t.Helper()
	listener, err := net.Listen(network, net.JoinHostPort(listenHost, "0"))
	if err != nil {
		return nil, nil, nil, err
	}
	deferClose(t, listener)

	client, err := net.Dial(network, listener.Addr().String())
	if err != nil {
		return nil, nil, nil, err
	}
	deferClose(t, client)
	server, err := listener.Accept()
	if err != nil {
		return nil, nil, nil, err
	}
	deferClose(t, server)

	if _, err := client.Write(createRequestData(socks5Version, command, destinationIP, port)); err != nil {
		return nil, nil, nil, err
	}
	reader := bufio.NewReader(server)
	req, err := NewRequest(reader)
	if err != nil {
		return nil, nil, nil, err
	}
	return client, server, req, nil
}

func readSocksReply(t *testing.T, reader io.Reader) (uint8, *AddrSpec) {
	t.Helper()
	var header [4]byte
	_, err := io.ReadFull(reader, header[:])
	require.NoError(t, err)
	require.Equal(t, socks5Version, header[0])
	require.Zero(t, header[2])

	addressReader := io.MultiReader(bytes.NewReader(header[3:4]), reader)
	addr, err := readAddrSpec(addressReader)
	require.NoError(t, err)
	return header[1], addr
}

func requireNoSocksReply(t *testing.T, conn net.Conn) {
	t.Helper()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(100*time.Millisecond)))
	var response [1]byte
	_, err := io.ReadFull(conn, response[:])
	var netErr net.Error
	require.ErrorAs(t, err, &netErr)
	require.True(t, netErr.Timeout())
	require.NoError(t, conn.SetReadDeadline(time.Time{}))
}

func deferClose(t *testing.T, closer io.Closer) {
	t.Helper()
	t.Cleanup(func() {
		if err := closer.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			t.Errorf("failed to close test resource: %v", err)
		}
	})
}

func TestEncodeUDPRequestUsesNetworkByteOrder(t *testing.T) {
	t.Parallel()
	packet, err := encodeUDPRequest(&AddrSpec{IP: net.ParseIP("192.0.2.1").To4(), Port: 0x1234}, nil)
	require.NoError(t, err)
	require.Equal(t, uint16(0x1234), binary.BigEndian.Uint16(packet[len(packet)-2:]))
}
