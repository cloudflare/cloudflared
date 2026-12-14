package edgediscovery

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/pkg/errors"
)

// DialEdge makes a TLS connection to a Cloudflare edge node
func DialEdge(
	ctx context.Context,
	timeout time.Duration,
	tlsConfig *tls.Config,
	edgeTCPAddr *net.TCPAddr,
	localIP net.IP,
) (net.Conn, error) {
	// Inherit from parent context so we can cancel (Ctrl-C) while dialing
	dialCtx, dialCancel := context.WithTimeout(ctx, timeout)
	defer dialCancel()

	dialer := net.Dialer{}
	if localIP != nil {
		dialer.LocalAddr = &net.TCPAddr{IP: localIP, Port: 0}
	}
	edgeConn, err := dialer.DialContext(dialCtx, "tcp", edgeTCPAddr.String())
	if err != nil {
		return nil, newDialError(err, "DialContext error")
	}

	tlsEdgeConn := tls.Client(edgeConn, tlsConfig)
	tlsEdgeConn.SetDeadline(time.Now().Add(timeout))

	if err = tlsEdgeConn.Handshake(); err != nil {
		return nil, newDialError(err, "TLS handshake with edge error")
	}
	// clear the deadline on the conn; http2 has its own timeouts
	tlsEdgeConn.SetDeadline(time.Time{})
	return tlsEdgeConn, nil
}

// DialEdgeViaProxy connects to host:port through the HTTP proxy from the environment
// (HTTPS_PROXY) using CONNECT, so the proxy resolves the hostname, then does the TLS handshake.
func DialEdgeViaProxy(ctx context.Context, timeout time.Duration, tlsConfig *tls.Config, hostPort string) (net.Conn, error) {
	target := &url.URL{Scheme: "https", Host: hostPort}
	proxyURL, err := http.ProxyFromEnvironment(&http.Request{URL: target})
	if err != nil || proxyURL == nil {
		return nil, newDialError(fmt.Errorf("no proxy configured for %s: %v", hostPort, err), "proxy lookup error")
	}
	return dialEdgeViaProxyURL(ctx, timeout, tlsConfig, hostPort, proxyURL)
}

func dialEdgeViaProxyURL(ctx context.Context, timeout time.Duration, tlsConfig *tls.Config, hostPort string, proxyURL *url.URL) (net.Conn, error) {
	if proxyURL.Scheme != "http" && proxyURL.Scheme != "https" {
		return nil, newDialError(fmt.Errorf("unsupported proxy scheme %q", proxyURL.Scheme), "unsupported proxy scheme")
	}
	dialCtx, dialCancel := context.WithTimeout(ctx, timeout)
	defer dialCancel()

	proxyAddr := proxyURL.Host
	if proxyURL.Port() == "" {
		defaultPort := "80"
		if proxyURL.Scheme == "https" {
			defaultPort = "443"
		}
		proxyAddr = net.JoinHostPort(proxyURL.Hostname(), defaultPort)
	}
	var d net.Dialer
	conn, err := d.DialContext(dialCtx, "tcp", proxyAddr)
	if err != nil {
		return nil, newDialError(err, "DialContext error (proxy)")
	}
	if proxyURL.Scheme == "https" {
		pc := tls.Client(conn, &tls.Config{ServerName: proxyURL.Hostname()})
		if err := pc.HandshakeContext(dialCtx); err != nil {
			_ = conn.Close()
			return nil, newDialError(err, "TLS handshake with proxy error")
		}
		conn = pc
	}
	_ = conn.SetDeadline(time.Now().Add(timeout))
	connectReq := &http.Request{Method: http.MethodConnect, URL: &url.URL{Opaque: hostPort}, Host: hostPort, Header: http.Header{}}
	if u := proxyURL.User; u != nil {
		pw, _ := u.Password()
		connectReq.SetBasicAuth(u.Username(), pw)
	}
	if err := connectReq.Write(conn); err != nil {
		_ = conn.Close()
		return nil, newDialError(err, "proxy CONNECT write error")
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, connectReq)
	if err != nil {
		_ = conn.Close()
		return nil, newDialError(err, "proxy CONNECT read error")
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_ = conn.Close()
		return nil, newDialError(fmt.Errorf("proxy returned %s", resp.Status), "proxy CONNECT error")
	}
	_ = conn.SetDeadline(time.Time{})
	if br.Buffered() > 0 {
		_ = conn.Close()
		return nil, newDialError(errors.New("unexpected data after proxy CONNECT response"), "proxy CONNECT error")
	}

	tlsEdgeConn := tls.Client(conn, tlsConfig)
	_ = tlsEdgeConn.SetDeadline(time.Now().Add(timeout))
	if err = tlsEdgeConn.Handshake(); err != nil {
		_ = conn.Close()
		return nil, newDialError(err, "TLS handshake with edge error")
	}
	_ = tlsEdgeConn.SetDeadline(time.Time{})
	return tlsEdgeConn, nil
}

// DialError is an error returned from DialEdge
type DialError struct {
	cause error
}

func newDialError(err error, message string) error {
	return DialError{cause: errors.Wrap(err, message)}
}

func (e DialError) Error() string {
	return e.cause.Error()
}

func (e DialError) Cause() error {
	return e.cause
}
