package socks

import (
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	"github.com/rs/zerolog"

	"github.com/cloudflare/cloudflared/ipaccess"
)

// RequestHandler is the functions needed to handle a SOCKS5 command
type RequestHandler interface {
	Handle(*Request, io.ReadWriter) error
}

// StandardRequestHandler implements the base socks5 command processing
type StandardRequestHandler struct {
	dialer       Dialer
	accessPolicy *ipaccess.Policy
	bindTimeout  time.Duration
}

// NewRequestHandler creates a standard SOCKS5 request handler
// This handles the SOCKS5 commands and proxies them to their destination
func NewRequestHandler(dialer Dialer, accessPolicy *ipaccess.Policy) RequestHandler {
	return &StandardRequestHandler{
		dialer:       dialer,
		accessPolicy: accessPolicy,
		bindTimeout:  defaultBindTimeout,
	}
}

// Handle processes and responds to socks5 commands
func (h *StandardRequestHandler) Handle(req *Request, conn io.ReadWriter) error {
	if req == nil || req.DestAddr == nil {
		return replyFailure(conn, addrTypeNotSupported, errors.New("SOCKS request has no destination address"))
	}

	switch req.Command {
	case connectCommand:
		return h.handleConnect(conn, req)
	case bindCommand:
		return h.handleBind(conn, req)
	case associateCommand:
		return h.handleAssociate(conn, req)
	default:
		if err := sendReply(conn, commandNotSupported, nil); err != nil {
			return fmt.Errorf("failed to send reply: %w", err)
		}
		return fmt.Errorf("unsupported command: %v", req.Command)
	}
}

// handleConnect is used to handle a connect command
func (h *StandardRequestHandler) handleConnect(conn io.ReadWriter, req *Request) (retErr error) {
	if h.accessPolicy != nil {
		if req.DestAddr.IP == nil {
			addr, err := net.ResolveIPAddr("ip", req.DestAddr.FQDN)
			if err != nil {
				if replyErr := sendReply(conn, ruleFailure, req.DestAddr); replyErr != nil {
					return fmt.Errorf("failed to send access-policy reply: %w", replyErr)
				}
				return fmt.Errorf("unable to resolve host to confirm access: %w", err)
			}

			req.DestAddr.IP = addr.IP
		}
		if allowed, rule := h.accessPolicy.Allowed(req.DestAddr.IP, req.DestAddr.Port); !allowed {
			if err := sendReply(conn, ruleFailure, req.DestAddr); err != nil {
				return fmt.Errorf("failed to send access-policy reply: %w", err)
			}
			if rule != nil {
				return fmt.Errorf("connect to %v denied due to iprule: %s", req.DestAddr, rule.String())
			}
			return fmt.Errorf("connect to %v denied", req.DestAddr)
		}
	}

	target, localAddr, err := h.dialer.Dial(req.DestAddr.Address())
	if err != nil {
		msg := err.Error()
		resp := hostUnreachable
		if strings.Contains(msg, "refused") {
			resp = connectionRefused
		} else if strings.Contains(msg, "network is unreachable") {
			resp = networkUnreachable
		}
		if err := sendReply(conn, resp, nil); err != nil {
			return fmt.Errorf("failed to send reply: %w", err)
		}
		return fmt.Errorf("connect to %v failed: %w", req.DestAddr, err)
	}
	defer func() {
		if err := target.Close(); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("failed to close CONNECT target: %w", err))
		}
	}()

	// Send success
	if err := sendReply(conn, successReply, localAddr); err != nil {
		return fmt.Errorf("failed to send reply: %w", err)
	}

	// Start proxying
	proxyDone := make(chan error, 2)

	go func() {
		_, e := io.Copy(target, req.bufConn)
		proxyDone <- e
	}()

	go func() {
		_, e := io.Copy(conn, target)
		proxyDone <- e
	}()

	// Wait for both
	for i := 0; i < 2; i++ {
		e := <-proxyDone
		if e != nil {
			return e
		}
	}
	return nil
}

func (h *StandardRequestHandler) handleBind(conn io.ReadWriter, req *Request) (retErr error) {
	control, err := requireTCPControl(conn)
	if err != nil {
		return replyFailure(conn, serverFailure, err)
	}

	peerIPs, err := requestedPeerIPs(req.DestAddr)
	if err != nil {
		return replyFailure(conn, hostUnreachable, err)
	}

	listenAddr, err := bindLocalAddr(control, peerIPs)
	if err != nil {
		return replyFailure(conn, serverFailure, err)
	}

	listener, err := net.ListenTCP(tcpNetwork(listenAddr.IP), listenAddr)
	if err != nil {
		return replyFailure(conn, serverFailure, fmt.Errorf("failed to create BIND listener: %w", err))
	}
	defer func() {
		if err := listener.Close(); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("failed to close BIND listener: %w", err))
		}
	}()

	if err := sendReply(conn, successReply, tcpAddrSpec(listener.Addr())); err != nil {
		return fmt.Errorf("failed to send BIND listener reply: %w", err)
	}

	watcher := watchControlConnection(control, req.bufConn)
	peer, peerAddr, err := h.acceptBindPeer(listener, watcher, peerIPs, req.DestAddr.Port)
	watchErr := watcher.stop()
	if err != nil {
		if errors.Is(err, errBindTimeout) {
			if replyErr := sendReply(conn, hostUnreachable, nil); replyErr != nil {
				return fmt.Errorf("failed to send BIND timeout reply: %w", replyErr)
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	if watchErr != nil {
		if peer != nil {
			if closeErr := peer.Close(); closeErr != nil {
				return fmt.Errorf("failed to close peer connection after control failure: %w", closeErr)
			}
		}
		return fmt.Errorf("BIND control connection ended: %w", watchErr)
	}
	defer func() {
		if err := peer.Close(); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("failed to close BIND peer: %w", err))
		}
	}()

	if err := sendReply(conn, successReply, peerAddr); err != nil {
		return fmt.Errorf("failed to send BIND peer reply: %w", err)
	}

	return proxyBidirectional(control, req.bufConn, peer)
}

func (h *StandardRequestHandler) handleAssociate(conn io.ReadWriter, req *Request) (retErr error) {
	control, err := requireTCPControl(conn)
	if err != nil {
		return replyFailure(conn, serverFailure, err)
	}

	localAddr, err := tcpLocalAddr(control)
	if err != nil {
		return replyFailure(conn, serverFailure, err)
	}

	clientIP, err := requestedClientIP(req.DestAddr, control)
	if err != nil {
		return replyFailure(conn, hostUnreachable, fmt.Errorf("invalid UDP client address: %w", err))
	}

	udpConn, err := net.ListenUDP(udpNetwork(localAddr.IP), &net.UDPAddr{IP: localAddr.IP})
	if err != nil {
		return replyFailure(conn, serverFailure, fmt.Errorf("failed to create UDP relay: %w", err))
	}
	defer func() {
		if err := udpConn.Close(); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("failed to close UDP relay: %w", err))
		}
	}()

	relayAddr := udpConn.LocalAddr().(*net.UDPAddr)
	if err := sendReply(conn, successReply, &AddrSpec{IP: relayAddr.IP, Port: relayAddr.Port}); err != nil {
		return fmt.Errorf("failed to send UDP ASSOCIATE reply: %w", err)
	}

	clientAddr := requestedUDPAddr(clientIP, req.DestAddr.Port)
	watcher := watchControlConnection(control, req.bufConn)
	defer func() {
		if err := watcher.stop(); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("failed to stop SOCKS control watcher: %w", err))
		}
	}()

	return h.serveUDPAssociation(udpConn, clientIP, req.DestAddr.Port, clientAddr, watcher)
}

func (h *StandardRequestHandler) serveUDPAssociation(udpConn *net.UDPConn, clientIP net.IP, clientPort int, clientAddr *net.UDPAddr, watcher *controlWatcher) error {
	packet := make([]byte, 65535)
	for {
		select {
		case <-watcher.done:
			if watcher.err != nil && !errors.Is(watcher.err, io.EOF) {
				return fmt.Errorf("SOCKS control connection ended: %w", watcher.err)
			}
			return nil
		default:
		}

		if err := udpConn.SetReadDeadline(time.Now().Add(controlPollInterval)); err != nil {
			return fmt.Errorf("failed to set UDP relay read deadline: %w", err)
		}

		n, source, err := udpConn.ReadFromUDP(packet)
		if err != nil {
			if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
				select {
				case <-watcher.done:
					if watcher.err != nil && !errors.Is(watcher.err, io.EOF) {
						return fmt.Errorf("SOCKS control connection ended: %w", watcher.err)
					}
					return nil
				default:
					continue
				}
			}
			return fmt.Errorf("failed to read UDP relay packet: %w", err)
		}

		if clientAddr == nil {
			if !sameIP(source.IP, clientIP) || !validClientPort(source.Port, clientPort) {
				continue
			}
			clientAddr = cloneUDPAddr(source)
		}

		if sameUDPAddr(source, clientAddr) {
			destination, payload, err := parseUDPRequest(packet[:n])
			if err != nil {
				// Malformed and fragmented datagrams are discarded without ending the association.
				continue
			}

			remote, err := net.ResolveUDPAddr(udpNetwork(udpConn.LocalAddr().(*net.UDPAddr).IP), destination.Address())
			if err != nil {
				return fmt.Errorf("failed to resolve UDP destination %s: %w", destination, err)
			}
			if h.accessPolicy != nil {
				if allowed, rule := h.accessPolicy.Allowed(remote.IP, remote.Port); !allowed {
					if rule != nil {
						return fmt.Errorf("UDP destination %s denied due to iprule: %s", destination, rule.String())
					}
					return fmt.Errorf("UDP destination %s denied", destination)
				}
			}
			if _, err := udpConn.WriteToUDP(payload, remote); err != nil {
				return fmt.Errorf("failed to forward UDP packet to %s: %w", destination, err)
			}
			continue
		}

		if clientAddr == nil {
			continue
		}
		response, err := encodeUDPResponse(source, packet[:n])
		if err != nil {
			return fmt.Errorf("failed to encode UDP response from %s: %w", source, err)
		}
		if _, err := udpConn.WriteToUDP(response, clientAddr); err != nil {
			return fmt.Errorf("failed to forward UDP response to client %s: %w", clientAddr, err)
		}
	}
}

func proxyBidirectional(conn net.Conn, reader io.Reader, target net.Conn) (retErr error) {
	proxyDone := make(chan error, 2)
	go func() {
		_, err := io.Copy(target, reader)
		if err == nil {
			if closeWriter, ok := target.(interface{ CloseWrite() error }); ok {
				err = closeWriter.CloseWrite()
			}
		}
		proxyDone <- err
	}()
	go func() {
		_, err := io.Copy(conn, target)
		if err == nil {
			if closeWriter, ok := conn.(interface{ CloseWrite() error }); ok {
				err = closeWriter.CloseWrite()
			}
		}
		proxyDone <- err
	}()

	for i := 0; i < 2; i++ {
		if err := <-proxyDone; err != nil && retErr == nil {
			retErr = err
			if deadlineErr := target.SetDeadline(time.Now()); deadlineErr != nil {
				retErr = errors.Join(retErr, fmt.Errorf("failed to stop BIND peer relay after error: %w", deadlineErr))
			}
			if deadlineErr := conn.SetReadDeadline(time.Now()); deadlineErr != nil {
				retErr = errors.Join(retErr, fmt.Errorf("failed to stop BIND control read after relay error: %w", deadlineErr))
			}
		}
	}
	if err := conn.SetReadDeadline(time.Time{}); err != nil {
		retErr = errors.Join(retErr, fmt.Errorf("failed to clear BIND control read deadline: %w", err))
	}
	return retErr
}

func replyFailure(conn io.Writer, reply uint8, cause error) error {
	if err := sendReply(conn, reply, nil); err != nil {
		return fmt.Errorf("failed to send SOCKS failure reply: %w", err)
	}
	return cause
}

func StreamHandler(tunnelConn io.ReadWriter, originConn net.Conn, log *zerolog.Logger) {
	dialer := NewConnDialer(originConn)
	requestHandler := NewRequestHandler(dialer, nil)
	socksServer := NewConnectionHandler(requestHandler)

	if err := socksServer.Serve(tunnelConn); err != nil {
		log.Debug().Err(err).Msg("Socks stream handler error")
	}
}

func StreamNetHandler(tunnelConn io.ReadWriter, accessPolicy *ipaccess.Policy, log *zerolog.Logger) {
	dialer := NewNetDialer()
	requestHandler := NewRequestHandler(dialer, accessPolicy)
	socksServer := NewConnectionHandler(requestHandler)

	if err := socksServer.Serve(tunnelConn); err != nil {
		log.Debug().Err(err).Msg("Socks stream handler error")
	}
}
