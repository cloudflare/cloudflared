package socks

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"
)

const (
	defaultBindTimeout  = 5 * time.Minute
	controlPollInterval = 200 * time.Millisecond
)

var (
	errBindTimeout = errors.New("timed out waiting for BIND peer")
	errControlData = errors.New("unexpected data on SOCKS control connection")
)

type controlWatcher struct {
	done    chan struct{}
	stopCh  chan struct{}
	stopOne sync.Once
	err     error
}

func requireTCPControl(conn io.ReadWriter) (net.Conn, error) {
	// The WebSocket transport does not expose the address and close notifications
	// needed to advertise or manage these separate sockets.
	control, ok := conn.(net.Conn)
	if !ok {
		return nil, errors.New("SOCKS UDP ASSOCIATE and BIND require a TCP control connection")
	}
	return control, nil
}

func tcpLocalAddr(conn net.Conn) (*net.TCPAddr, error) {
	addr, ok := conn.LocalAddr().(*net.TCPAddr)
	if !ok {
		return nil, fmt.Errorf("control connection local address is not TCP: %T", conn.LocalAddr())
	}

	ip := append(net.IP(nil), addr.IP...)
	if ip == nil || ip.IsUnspecified() {
		var err error
		ip, err = localInterfaceIP(ip.To4() != nil)
		if err != nil {
			return nil, fmt.Errorf("unable to determine a local TCP address: %w", err)
		}
	} else if ip.To4() != nil {
		ip = append(net.IP(nil), ip.To4()...)
	} else {
		ip = append(net.IP(nil), ip.To16()...)
	}
	return &net.TCPAddr{IP: ip, Port: 0, Zone: addr.Zone}, nil
}

func bindLocalAddr(conn net.Conn, peerIPs []net.IP) (*net.TCPAddr, error) {
	addr, err := tcpLocalAddr(conn)
	if err != nil || len(peerIPs) == 0 {
		return addr, err
	}

	localIPv4 := addr.IP.To4() != nil
	for _, peerIP := range peerIPs {
		if (peerIP.To4() != nil) == localIPv4 {
			return addr, nil
		}
	}

	peerIP := peerIPs[0]
	if peerIP.IsLoopback() {
		if peerIP.To4() != nil {
			addr.IP = net.IPv4(127, 0, 0, 1)
		} else {
			addr.IP = net.IPv6loopback
		}
		return addr, nil
	}
	addr.IP, err = localInterfaceIP(peerIP.To4() != nil)
	if err != nil {
		return nil, fmt.Errorf("unable to determine a local BIND address: %w", err)
	}
	return addr, nil
}

func localInterfaceIP(ipv4 bool) (net.IP, error) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, fmt.Errorf("failed to enumerate local interfaces: %w", err)
	}
	for _, addr := range addrs {
		ip, _, err := net.ParseCIDR(addr.String())
		if err != nil || ip.IsLoopback() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() {
			continue
		}
		if (ip.To4() != nil) == ipv4 {
			if ipv4 {
				return append(net.IP(nil), ip.To4()...), nil
			}
			return append(net.IP(nil), ip.To16()...), nil
		}
	}
	family := 6
	if ipv4 {
		family = 4
	}
	return nil, fmt.Errorf("no non-loopback local IPv%d address is available", family)
}

func tcpNetwork(ip net.IP) string {
	if ip.To4() != nil {
		return "tcp4"
	}
	return "tcp6"
}

func udpNetwork(ip net.IP) string {
	if ip.To4() != nil {
		return "udp4"
	}
	return "udp6"
}

func requestedClientIP(addr *AddrSpec, control net.Conn) (net.IP, error) {
	if addr.FQDN != "" {
		ip, err := net.ResolveIPAddr("ip", addr.FQDN)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve UDP client address %q: %w", addr.FQDN, err)
		}
		return ip.IP, nil
	}
	if len(addr.IP) == 0 {
		return nil, errors.New("UDP client address is empty")
	}
	if addr.IP != nil && !addr.IP.IsUnspecified() {
		return append(net.IP(nil), addr.IP...), nil
	}
	if remote, ok := control.RemoteAddr().(*net.TCPAddr); ok && remote.IP != nil {
		return append(net.IP(nil), remote.IP...), nil
	}
	return nil, nil
}

func requestedUDPAddr(ip net.IP, port int) *net.UDPAddr {
	if ip == nil || port == 0 {
		return nil
	}
	return &net.UDPAddr{IP: append(net.IP(nil), ip...), Port: port}
}

func requestedPeerIPs(addr *AddrSpec) ([]net.IP, error) {
	if addr.FQDN != "" {
		ips, err := net.LookupIP(addr.FQDN)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve BIND peer %q: %w", addr.FQDN, err)
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("BIND peer %q resolved to no addresses", addr.FQDN)
		}
		return ips, nil
	}
	if len(addr.IP) == 0 {
		return nil, errors.New("BIND peer address is empty")
	}
	if addr.IP == nil || addr.IP.IsUnspecified() {
		return nil, nil
	}
	return []net.IP{append(net.IP(nil), addr.IP...)}, nil
}

func peerMatches(addr *net.TCPAddr, ips []net.IP, port int) bool {
	if port != 0 && addr.Port != port {
		return false
	}
	if len(ips) == 0 {
		return true
	}
	for _, ip := range ips {
		if ip.Equal(addr.IP) {
			return true
		}
	}
	return false
}

func (h *StandardRequestHandler) acceptBindPeer(listener *net.TCPListener, watcher *controlWatcher, peerIPs []net.IP, peerPort int) (net.Conn, *AddrSpec, error) {
	deadline := time.Now().Add(h.bindTimeout)
	for {
		select {
		case <-watcher.done:
			if watcher.err != nil {
				return nil, nil, watcher.err
			}
			return nil, nil, io.EOF
		default:
		}

		nextDeadline := time.Now().Add(controlPollInterval)
		if deadline.Before(nextDeadline) {
			nextDeadline = deadline
		}
		if err := listener.SetDeadline(nextDeadline); err != nil {
			return nil, nil, fmt.Errorf("failed to set BIND listener deadline: %w", err)
		}

		peer, err := listener.AcceptTCP()
		if err != nil {
			if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
				if !time.Now().Before(deadline) {
					return nil, nil, errBindTimeout
				}
				continue
			}
			return nil, nil, fmt.Errorf("failed to accept BIND peer: %w", err)
		}

		remote, ok := peer.RemoteAddr().(*net.TCPAddr)
		if !ok {
			if closeErr := peer.Close(); closeErr != nil {
				return nil, nil, fmt.Errorf("failed to close peer with invalid address: %w", closeErr)
			}
			continue
		}
		if !peerMatches(remote, peerIPs, peerPort) {
			if closeErr := peer.Close(); closeErr != nil {
				return nil, nil, fmt.Errorf("failed to close non-matching BIND peer: %w", closeErr)
			}
			continue
		}
		if h.accessPolicy != nil {
			if allowed, _ := h.accessPolicy.Allowed(remote.IP, remote.Port); !allowed {
				if closeErr := peer.Close(); closeErr != nil {
					return nil, nil, fmt.Errorf("failed to close BIND peer denied by access policy: %w", closeErr)
				}
				continue
			}
		}

		return peer, tcpAddrSpec(remote), nil
	}
}

func tcpAddrSpec(addr net.Addr) *AddrSpec {
	tcpAddr := addr.(*net.TCPAddr)
	return &AddrSpec{IP: append(net.IP(nil), tcpAddr.IP...), Port: tcpAddr.Port}
}

func sameIP(a, b net.IP) bool {
	return b == nil || a.Equal(b)
}

func validClientPort(sourcePort, requestedPort int) bool {
	return requestedPort == 0 || sourcePort == requestedPort
}

func sameUDPAddr(a, b *net.UDPAddr) bool {
	return a != nil && b != nil && a.Port == b.Port && a.IP.Equal(b.IP)
}

func cloneUDPAddr(addr *net.UDPAddr) *net.UDPAddr {
	return &net.UDPAddr{IP: append(net.IP(nil), addr.IP...), Port: addr.Port, Zone: addr.Zone}
}

func parseUDPRequest(packet []byte) (*AddrSpec, []byte, error) {
	if len(packet) < 4 {
		return nil, nil, errors.New("UDP request is shorter than its header")
	}
	if packet[0] != 0 || packet[1] != 0 {
		return nil, nil, errors.New("UDP request has non-zero reserved bytes")
	}
	if packet[2] != 0 {
		return nil, nil, errors.New("fragmented UDP requests are not supported")
	}

	addr := &AddrSpec{}
	offset := 4
	switch packet[3] {
	case ipv4Address:
		if len(packet) < offset+net.IPv4len+2 {
			return nil, nil, errors.New("truncated IPv4 UDP request")
		}
		addr.IP = append(net.IP(nil), packet[offset:offset+net.IPv4len]...)
		offset += net.IPv4len
	case ipv6Address:
		if len(packet) < offset+net.IPv6len+2 {
			return nil, nil, errors.New("truncated IPv6 UDP request")
		}
		addr.IP = append(net.IP(nil), packet[offset:offset+net.IPv6len]...)
		offset += net.IPv6len
	case fqdnAddress:
		if len(packet) <= offset {
			return nil, nil, errors.New("truncated FQDN UDP request")
		}
		length := int(packet[offset])
		offset++
		if length == 0 || len(packet) < offset+length+2 {
			return nil, nil, errors.New("invalid FQDN UDP request")
		}
		addr.FQDN = string(packet[offset : offset+length])
		offset += length
	default:
		return nil, nil, fmt.Errorf("unsupported UDP address type %d", packet[3])
	}

	addr.Port = int(packet[offset])<<8 | int(packet[offset+1])
	return addr, packet[offset+2:], nil
}

func encodeUDPResponse(source *net.UDPAddr, payload []byte) ([]byte, error) {
	port, err := portToUint16(source.Port)
	if err != nil {
		return nil, err
	}

	var addrType uint8
	var address []byte
	switch {
	case source.IP.To4() != nil:
		addrType = ipv4Address
		address = source.IP.To4()
	case source.IP.To16() != nil:
		addrType = ipv6Address
		address = source.IP.To16()
	default:
		return nil, fmt.Errorf("invalid UDP response address %s", source)
	}
	packet := make([]byte, 4+len(address)+2+len(payload))
	packet[3] = addrType
	copy(packet[4:], address)
	offset := 4 + len(address)
	binary.BigEndian.PutUint16(packet[offset:], port)
	copy(packet[offset+2:], payload)
	return packet, nil
}

func encodeUDPRequest(addr *AddrSpec, payload []byte) ([]byte, error) {
	port, err := portToUint16(addr.Port)
	if err != nil {
		return nil, err
	}

	header := []byte{0, 0, 0}
	switch {
	case addr.FQDN != "":
		if len(addr.FQDN) > 255 {
			return nil, errors.New("UDP FQDN is too long")
		}
		header = append(header, fqdnAddress, uint8(len(addr.FQDN)&0xff))
		header = append(header, addr.FQDN...)
	case addr.IP.To4() != nil:
		header = append(header, ipv4Address)
		header = append(header, addr.IP.To4()...)
	case addr.IP.To16() != nil:
		header = append(header, ipv6Address)
		header = append(header, addr.IP.To16()...)
	default:
		return nil, errors.New("UDP destination has no valid address")
	}
	header = append(header, 0, 0)
	binary.BigEndian.PutUint16(header[len(header)-2:], port)
	return append(header, payload...), nil
}

func watchControlConnection(conn net.Conn, reader io.Reader) *controlWatcher {
	watcher := &controlWatcher{
		done:   make(chan struct{}),
		stopCh: make(chan struct{}),
	}
	go func() {
		var result error
		buffer := []byte{0}
	readLoop:
		for {
			if err := conn.SetReadDeadline(time.Now().Add(controlPollInterval)); err != nil {
				result = fmt.Errorf("failed to set control connection read deadline: %w", err)
				break
			}
			n, err := reader.Read(buffer)
			if n > 0 {
				result = errControlData
				break
			}
			if err != nil {
				if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
					select {
					case <-watcher.stopCh:
						break readLoop
					default:
						continue
					}
				}
				result = err
				break
			}
			select {
			case <-watcher.stopCh:
				break readLoop
			default:
				continue
			}
		}

		if err := conn.SetReadDeadline(time.Time{}); err != nil && result == nil {
			result = fmt.Errorf("failed to clear control connection read deadline: %w", err)
		}
		watcher.err = result
		close(watcher.done)
	}()
	return watcher
}

func (w *controlWatcher) stop() error {
	w.stopOne.Do(func() {
		close(w.stopCh)
	})
	<-w.done
	if w.err == io.EOF {
		return nil
	}
	return w.err
}
