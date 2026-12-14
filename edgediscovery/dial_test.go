package edgediscovery

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// startConnectProxy starts an HTTP proxy that answers CONNECT by tunnelling to target, regardless of the
// requested host. It returns the proxy URL and a channel that receives each requested CONNECT host.
func startConnectProxy(t *testing.T, target string, status int) (*url.URL, <-chan string) {
	t.Helper()
	hosts := make(chan string, 4)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				req, err := http.ReadRequest(bufio.NewReader(c))
				if err != nil || req.Method != http.MethodConnect {
					return
				}
				hosts <- req.Host
				if status != http.StatusOK {
					_, _ = io.WriteString(c, fmt.Sprintf("HTTP/1.1 %d %s\r\n\r\n", status, http.StatusText(status)))
					return
				}
				up, err := net.Dial("tcp", target)
				if err != nil {
					return
				}
				defer func() { _ = up.Close() }()
				_, _ = io.WriteString(c, "HTTP/1.1 200 Connection Established\r\n\r\n")
				go func() { _, _ = io.Copy(up, c) }()
				_, _ = io.Copy(c, up)
			}()
		}
	}()
	return &url.URL{Scheme: "http", Host: l.Addr().String()}, hosts
}

func TestDialEdgeViaProxyURL(t *testing.T) {
	t.Parallel()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	t.Cleanup(srv.Close)
	proxyURL, hosts := startConnectProxy(t, srv.Listener.Addr().String(), http.StatusOK)

	pool := srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	conn, err := dialEdgeViaProxyURL(context.Background(), time.Second*5,
		&tls.Config{RootCAs: pool, ServerName: "example.com"}, "region1.v2.argotunnel.com:7844", proxyURL)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	// the proxy was asked to resolve the hostname itself
	assert.Equal(t, "region1.v2.argotunnel.com:7844", <-hosts)
	_, ok := conn.(*tls.Conn)
	assert.True(t, ok)
}

func TestDialEdgeViaProxyURLRejected(t *testing.T) {
	t.Parallel()
	proxyURL, _ := startConnectProxy(t, "127.0.0.1:1", http.StatusForbidden)

	_, err := dialEdgeViaProxyURL(context.Background(), time.Second*5, &tls.Config{}, "region1.v2.argotunnel.com:7844", proxyURL)
	require.Error(t, err)
	require.ErrorAs(t, err, new(DialError))
	assert.Contains(t, err.Error(), "403")
}

func TestDialEdgeViaProxyURLUnsupportedScheme(t *testing.T) {
	t.Parallel()
	_, err := dialEdgeViaProxyURL(context.Background(), time.Second, &tls.Config{}, "example.com:7844", &url.URL{Scheme: "socks5", Host: "127.0.0.1:1080"})
	require.Error(t, err)
	require.ErrorAs(t, err, new(DialError))
}
